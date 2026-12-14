//! Engine-backed project root authority for Den web view file commands.
//!
//! The web view passes only a project ID. Rust resolves that project's attached
//! roots from the engine over the authenticated sidecar connection, caches them
//! while subscribed to `/v1/events`, and fails closed when the engine is
//! unavailable or reports a project change.

use std::collections::HashMap;
use std::io::{BufRead, BufReader};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use crate::sidecar::daemon::attach_existing_daemon;
use crate::sidecar::{SidecarInfo, SidecarState};

const FETCH_TIMEOUT: Duration = Duration::from_secs(5);
const SSE_CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
const SSE_RECONNECT_DELAY: Duration = Duration::from_millis(500);
const MAX_PROJECT_ID_LEN: usize = 128;
const MAX_REFRESH_ATTEMPTS: usize = 3;

#[derive(Debug, Default)]
struct CacheState {
    endpoint: Option<(u16, u64)>,
    watcher_endpoint: Option<(u16, u64)>,
    watcher_connected: bool,
    /// Monotonically incremented on every endpoint swap, SSE connection state
    /// transition, project-change event, resync, or lookup error so an
    /// in-flight GET can never repopulate the cache with or return stale roots.
    invalidation_seq: u64,
    entries: HashMap<String, Vec<String>>,
}

/// Per-project cache of engine-verified attached root paths.
#[derive(Clone, Default)]
pub struct ProjectRootsCache {
    inner: Arc<Mutex<CacheState>>,
    #[cfg(test)]
    watcher_disabled: bool,
}

impl ProjectRootsCache {
    pub fn new() -> Self {
        Self::default()
    }

    #[cfg(test)]
    pub(crate) fn new_without_watcher() -> Self {
        Self {
            inner: Arc::new(Mutex::new(CacheState::default())),
            watcher_disabled: true,
        }
    }

    /// Resolves the attached root paths for `project_id` from the engine,
    /// using the cache only while the SSE watcher is connected for the same
    /// engine endpoint and generation.
    pub fn roots_for_project(
        &self,
        sidecar: &SidecarInfo,
        project_id: &str,
    ) -> Result<Vec<String>, String> {
        self.roots_for_project_with(sidecar, project_id, fetch_project_roots)
    }

    fn roots_for_project_with<F>(
        &self,
        sidecar: &SidecarInfo,
        project_id: &str,
        mut fetcher: F,
    ) -> Result<Vec<String>, String>
    where
        F: FnMut(&SidecarInfo, &str) -> Result<Vec<String>, String>,
    {
        let project_id = validate_project_id(project_id)?;
        let endpoint = (sidecar.port, sidecar.generation);

        for _ in 0..MAX_REFRESH_ATTEMPTS {
            let (seq_before, connected_before, should_spawn_watcher) = {
                let mut state = self.inner.lock().unwrap();
                if let Some((_, current_gen)) = state.endpoint {
                    if current_gen > sidecar.generation {
                        return Err(
                            "engine connection generation is obsolete; refusing stale root lookup"
                                .to_string(),
                        );
                    }
                }
                if state.endpoint != Some(endpoint) {
                    state.endpoint = Some(endpoint);
                    state.watcher_connected = false;
                    state.entries.clear();
                    state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
                }
                if state.watcher_connected {
                    if let Some(cached) = state.entries.get(project_id) {
                        return Ok(cached.clone());
                    }
                }
                let spawn = state.watcher_endpoint != Some(endpoint);
                if spawn {
                    state.watcher_endpoint = Some(endpoint);
                }
                (state.invalidation_seq, state.watcher_connected, spawn)
            };

            #[cfg(test)]
            let spawn_allowed = !self.watcher_disabled;
            #[cfg(not(test))]
            let spawn_allowed = true;

            if should_spawn_watcher && spawn_allowed {
                spawn_sse_watcher(self.inner.clone(), sidecar.clone());
            }

            match fetcher(sidecar, project_id) {
                Ok(roots) => {
                    let mut state = self.inner.lock().unwrap();
                    // Reject any response from an obsolete engine endpoint.
                    if state.endpoint != Some(endpoint) {
                        return Err(
                            "engine connection changed during project root lookup".to_string(),
                        );
                    }
                    // If an SSE event or connection change invalidated state while
                    // this GET was in flight, discard the stale response and refresh.
                    if state.invalidation_seq != seq_before {
                        continue;
                    }
                    if state.watcher_connected && connected_before {
                        state.entries.insert(project_id.to_string(), roots.clone());
                    }
                    return Ok(roots);
                }
                Err(err) => {
                    let mut state = self.inner.lock().unwrap();
                    state.entries.remove(project_id);
                    state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
                    return Err(err);
                }
            }
        }

        Err("project roots changed during lookup; refusing stale authority".to_string())
    }

    #[cfg(test)]
    pub(crate) fn apply_sse_data_for_test(&self, data: &str) {
        let mut state = self.inner.lock().unwrap();
        handle_sse_data(&mut state, data);
    }

    #[cfg(test)]
    pub(crate) fn set_watcher_connected_for_test(&self, endpoint: (u16, u64), connected: bool) {
        let mut state = self.inner.lock().unwrap();
        state.endpoint = Some(endpoint);
        state.watcher_connected = connected;
        state.entries.clear();
        state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
    }

    #[cfg(test)]
    pub(crate) fn is_watcher_connected(&self) -> bool {
        self.inner.lock().unwrap().watcher_connected
    }
}

/// Resolves the active authenticated sidecar connection for file commands.
pub(crate) fn active_sidecar(state: &SidecarState) -> Result<SidecarInfo, String> {
    if let Some(info) = state.cached_info() {
        return Ok(info);
    }
    attach_existing_daemon()?
        .ok_or_else(|| "project root verification requires a running engine".to_string())
}

pub(crate) fn validate_project_id(raw: &str) -> Result<&str, String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err("project_id is required".to_string());
    }
    if trimmed.len() > MAX_PROJECT_ID_LEN {
        return Err("project_id is invalid".to_string());
    }
    if !trimmed
        .bytes()
        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
    {
        return Err("project_id is invalid".to_string());
    }
    Ok(trimmed)
}

fn fetch_project_roots(sidecar: &SidecarInfo, project_id: &str) -> Result<Vec<String>, String> {
    let agent = ureq::AgentBuilder::new()
        .timeout_connect(FETCH_TIMEOUT)
        .timeout_read(FETCH_TIMEOUT)
        .timeout_write(FETCH_TIMEOUT)
        .build();
    let url = format!("http://127.0.0.1:{}/v1/projects/{project_id}", sidecar.port);
    let response = agent
        .get(&url)
        .set("Authorization", &format!("Bearer {}", sidecar.api_token))
        .call();
    match response {
        Ok(resp) => {
            let project: serde_json::Value = serde_json::from_reader(resp.into_reader())
                .map_err(|e| format!("decode project roots from engine: {e}"))?;
            let returned_id = project
                .get("id")
                .and_then(|v| v.as_str())
                .ok_or_else(|| "engine response missing project id".to_string())?;
            if returned_id != project_id {
                return Err("engine returned mismatched project_id".to_string());
            }
            let roots = project
                .get("roots")
                .and_then(|v| v.as_array())
                .map(|entries| {
                    entries
                        .iter()
                        .filter_map(|entry| entry.get("path").and_then(|p| p.as_str()))
                        .map(|p| p.trim().to_string())
                        .filter(|p| !p.is_empty())
                        .collect()
                })
                .unwrap_or_default();
            Ok(roots)
        }
        Err(ureq::Error::Status(404, _)) => Err("project not found".to_string()),
        Err(ureq::Error::Status(status, _)) => {
            Err(format!("engine rejected project root lookup (HTTP {status})"))
        }
        Err(err) => Err(format!("could not verify project roots with engine: {err}")),
    }
}

fn spawn_sse_watcher(inner: Arc<Mutex<CacheState>>, sidecar: SidecarInfo) {
    let endpoint = (sidecar.port, sidecar.generation);
    std::thread::spawn(move || loop {
        if inner.lock().unwrap().endpoint != Some(endpoint) {
            return;
        }
        let agent = ureq::AgentBuilder::new()
            .timeout_connect(SSE_CONNECT_TIMEOUT)
            .build();
        let url = format!(
            "http://127.0.0.1:{}/v1/events?topics=project",
            sidecar.port
        );
        let response = agent
            .get(&url)
            .set("Authorization", &format!("Bearer {}", sidecar.api_token))
            .set("Accept", "text/event-stream")
            .call();
        if let Ok(resp) = response {
            {
                let mut state = inner.lock().unwrap();
                if state.endpoint != Some(endpoint) {
                    return;
                }
                state.entries.clear();
                state.watcher_connected = true;
                state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
            }
            let reader = BufReader::new(resp.into_reader());
            for line in reader.lines() {
                let Ok(line) = line else {
                    break;
                };
                if let Some(data) = line.strip_prefix("data:") {
                    let mut state = inner.lock().unwrap();
                    if state.endpoint != Some(endpoint) {
                        return;
                    }
                    handle_sse_data(&mut state, data.trim());
                }
            }
        }
        {
            let mut state = inner.lock().unwrap();
            if state.endpoint != Some(endpoint) {
                return;
            }
            state.watcher_connected = false;
            state.entries.clear();
            state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
        }
        std::thread::sleep(SSE_RECONNECT_DELAY);
    });
}

fn handle_sse_data(state: &mut CacheState, data: &str) {
    if data.is_empty() {
        return;
    }
    let Ok(envelope) = serde_json::from_str::<serde_json::Value>(data) else {
        state.entries.clear();
        state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
        return;
    };
    let topic = envelope
        .get("topic")
        .and_then(|v| v.as_str())
        .unwrap_or("");
    let payload = envelope.get("payload");
    match topic {
        "project" => {
            let project_id = payload
                .and_then(|p| p.get("id"))
                .and_then(|v| v.as_str())
                .or_else(|| {
                    payload
                        .and_then(|p| p.get("project"))
                        .and_then(|p| p.get("id"))
                        .and_then(|v| v.as_str())
                });
            if let Some(id) = project_id {
                state.entries.remove(id);
            } else {
                state.entries.clear();
            }
            state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
        }
        "resync" => {
            state.entries.clear();
            state.invalidation_seq = state.invalidation_seq.wrapping_add(1);
        }
        _ => {}
    }
}

#[cfg(test)]
#[path = "project_roots_tests.rs"]
mod tests;
