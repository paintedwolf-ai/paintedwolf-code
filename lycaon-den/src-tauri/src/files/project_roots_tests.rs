use std::collections::HashMap;
use std::io::{BufRead, BufReader, Write};
use std::net::TcpListener;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use super::*;
use crate::files::open_local_path::validate_file_for_project;
use crate::files::read_path_bytes::{path_kind_for_project, read_path_bytes_for_project};
use crate::files::reveal_in_file_manager::validate_reveal_for_project;
use crate::test_support::TempDir;

struct MockEngine {
    port: u16,
    token: String,
    projects: Arc<Mutex<HashMap<String, Vec<String>>>>,
    fail_status: Arc<Mutex<Option<u16>>>,
    project_fetches: Arc<AtomicUsize>,
    sse_sender: Arc<Mutex<Option<std::net::TcpStream>>>,
    stop: Arc<AtomicBool>,
    handle: Option<thread::JoinHandle<std::io::Result<()>>>,
}

impl MockEngine {
    fn start(token: &str) -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").expect("bind mock engine");
        let port = listener.local_addr().expect("mock addr").port();

        let projects: Arc<Mutex<HashMap<String, Vec<String>>>> =
            Arc::new(Mutex::new(HashMap::new()));
        let fail_status: Arc<Mutex<Option<u16>>> = Arc::new(Mutex::new(None));
        let project_fetches = Arc::new(AtomicUsize::new(0));
        let sse_sender: Arc<Mutex<Option<std::net::TcpStream>>> = Arc::new(Mutex::new(None));
        let stop = Arc::new(AtomicBool::new(false));

        let expected_auth = format!("Authorization: Bearer {token}");
        let projects_t = projects.clone();
        let fail_t = fail_status.clone();
        let fetches_t = project_fetches.clone();
        let sse_t = sse_sender.clone();
        let stop_t = stop.clone();

        let handle = thread::spawn(move || -> std::io::Result<()> {
            while !stop_t.load(Ordering::Acquire) {
                match listener.accept() {
                    Ok((mut stream, _)) => {
                        if stop_t.load(Ordering::Acquire) {
                            break;
                        }
                        let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                        let mut reader = BufReader::new(stream.try_clone().expect("clone stream"));
                        let mut req_line = String::new();
                        if reader.read_line(&mut req_line).is_err() {
                            continue;
                        }
                        let mut authed = false;
                        loop {
                            let mut line = String::new();
                            if reader.read_line(&mut line).is_err() || line == "\r\n" || line.is_empty() {
                                break;
                            }
                            if line.trim().eq_ignore_ascii_case(&expected_auth) {
                                authed = true;
                            }
                        }
                        let path = req_line.split_whitespace().nth(1).unwrap_or("");
                        if !authed {
                            let _ = write!(
                                stream,
                                "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                            );
                            continue;
                        }
                        if path.starts_with("/v1/events") {
                            let _ = write!(
                                stream,
                                "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\n\r\n: connected\n\n"
                            );
                            let _ = stream.flush();
                            *sse_t.lock().unwrap() = Some(stream);
                            continue;
                        }
                        if let Some(project_id) = path.strip_prefix("/v1/projects/") {
                            fetches_t.fetch_add(1, Ordering::AcqRel);
                            if let Some(status) = *fail_t.lock().unwrap() {
                                let _ = write!(
                                    stream,
                                    "HTTP/1.1 {status} Error\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                                );
                                continue;
                            }
                            let maybe_roots = projects_t.lock().unwrap().get(project_id).cloned();
                            match maybe_roots {
                                Some(roots) => {
                                    let roots_json: Vec<_> = roots
                                        .into_iter()
                                        .map(|p| serde_json::json!({ "path": p }))
                                        .collect();
                                    let body = serde_json::json!({
                                        "id": project_id,
                                        "roots": roots_json,
                                    })
                                    .to_string();
                                    let _ = write!(
                                        stream,
                                        "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
                                        body.len(),
                                        body
                                    );
                                }
                                None => {
                                    let _ = write!(
                                        stream,
                                        "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                                    );
                                }
                            }
                        }
                    }
                    Err(err) => {
                        if stop_t.load(Ordering::Acquire) {
                            break;
                        }
                        return Err(err);
                    }
                }
            }
            Ok(())
        });

        Self {
            port,
            token: token.to_string(),
            projects,
            fail_status,
            project_fetches,
            sse_sender,
            stop,
            handle: Some(handle),
        }
    }

    fn sidecar(&self) -> SidecarInfo {
        SidecarInfo {
            port: self.port,
            api_token: self.token.clone(),
            generation: 1,
        }
    }

    fn set_roots(&self, project_id: &str, roots: Vec<String>) {
        self.projects
            .lock()
            .unwrap()
            .insert(project_id.to_string(), roots);
    }

    fn set_fail_status(&self, status: Option<u16>) {
        *self.fail_status.lock().unwrap() = status;
    }

    fn emit_project_event(&self, project_id: &str, action: &str) {
        let payload = serde_json::json!({
            "topic": "project",
            "payload": { "action": action, "id": project_id }
        })
        .to_string();
        if let Some(stream) = self.sse_sender.lock().unwrap().as_mut() {
            let _ = write!(stream, "data: {payload}\n\n");
            let _ = stream.flush();
        }
    }

    fn fetches(&self) -> usize {
        self.project_fetches.load(Ordering::Acquire)
    }
}

impl Drop for MockEngine {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        let _ = self.sse_sender.lock().unwrap().take();
        let _ = std::net::TcpStream::connect(("127.0.0.1", self.port));
        if let Some(handle) = self.handle.take() {
            match handle.join() {
                Ok(Ok(())) => {}
                Ok(Err(err)) => {
                    if !thread::panicking() {
                        panic!("mock engine accept failed unexpectedly: {err}");
                    }
                }
                Err(payload) => {
                    if !thread::panicking() {
                        std::panic::resume_unwind(payload);
                    }
                }
            }
        }
    }
}

fn wait_for_watcher(cache: &ProjectRootsCache) {
    for _ in 0..200 {
        if cache.is_watcher_connected() {
            return;
        }
        thread::sleep(Duration::from_millis(10));
    }
    panic!("SSE watcher did not connect in time");
}

fn wait_for_invalidation(cache: &ProjectRootsCache, seq_before: u64) {
    for _ in 0..100 {
        if cache.inner.lock().unwrap().invalidation_seq != seq_before {
            return;
        }
        thread::sleep(Duration::from_millis(10));
    }
    panic!("SSE project update did not advance invalidation_seq in time");
}

/// read_path_bytes for an outside file with a forged or real project ID is refused;
/// only engine-provided roots apply.
#[test]
fn c11_w1_forged_project_id_refuses_outside_read() {
    let engine = MockEngine::start("secret-token");
    let dir = TempDir::new("c11-w1");
    let outside_dir = TempDir::new("c11-w1-outside");
    let outside_file = outside_dir.path().join("outside-secret.txt");
    std::fs::write(&outside_file, b"outside-secret").unwrap();
    let outside_path = outside_file.to_string_lossy().to_string();
    let root = dir.path().to_string_lossy().to_string();
    engine.set_roots("proj-real", vec![root]);

    let cache = ProjectRootsCache::new_without_watcher();
    let sidecar = engine.sidecar();

    // Forged project ID is rejected by the engine.
    let err = read_path_bytes_for_project(&cache, &sidecar, &outside_path, "forged-project-id", 4096)
        .unwrap_err();
    assert_eq!(err.code, "unsupported_attachment");
    assert!(err.message.contains("project not found"), "got {:?}", err);

    // Even with a real project ID, a file outside engine-provided roots is refused.
    let err = read_path_bytes_for_project(&cache, &sidecar, &outside_path, "proj-real", 4096)
        .unwrap_err();
    assert_eq!(err.code, "unsupported_attachment");
    assert!(err.message.contains("outside"), "got {:?}", err);

    // Path-traversal project IDs are rejected before contacting the engine.
    let before = engine.fetches();
    let err = read_path_bytes_for_project(&cache, &sidecar, &outside_path, "../other", 4096)
        .unwrap_err();
    assert_eq!(err.code, "unsupported_attachment");
    assert_eq!(engine.fetches(), before);
}

/// Path inside a real root reached through a symbolic link is refused by the jailed walk.
#[test]
#[cfg(unix)]
fn c11_w2_symlink_inside_real_root_refused() {
    let engine = MockEngine::start("secret-token");
    let dir = TempDir::new("c11-w2-root");
    let outside = TempDir::new("c11-w2-outside");
    let secret = outside.path().join("sentinel.txt");
    std::fs::write(&secret, b"outside-secret").unwrap();
    let link = dir.path().join("escape.txt");
    std::os::unix::fs::symlink(&secret, &link).unwrap();

    engine.set_roots("proj-1", vec![dir.path().to_string_lossy().to_string()]);
    let cache = ProjectRootsCache::new_without_watcher();
    let sidecar = engine.sidecar();

    let err = read_path_bytes_for_project(
        &cache,
        &sidecar,
        &link.to_string_lossy(),
        "proj-1",
        4096,
    )
    .unwrap_err();
    assert_eq!(err.code, "unsupported_attachment");
    assert!(err.message.contains("symbolic"), "got {:?}", err);
}

/// Ordinary attachment inside a project succeeds without an approval card.
#[test]
fn c11_w3_ordinary_attachment_inside_project_succeeds() {
    let engine = MockEngine::start("secret-token");
    let dir = TempDir::new("c11-w3");
    let file = dir.path().join("notes.txt");
    std::fs::write(&file, b"ordinary attachment").unwrap();

    engine.set_roots("proj-1", vec![dir.path().to_string_lossy().to_string()]);
    let cache = ProjectRootsCache::new_without_watcher();
    let sidecar = engine.sidecar();

    let got = read_path_bytes_for_project(
        &cache,
        &sidecar,
        &file.to_string_lossy(),
        "proj-1",
        4096,
    )
    .expect("ordinary attachment read must succeed");
    assert_eq!(got, b"ordinary attachment");
}

/// Covers revoked roots, project changes (root additions), and SSE cache invalidation
/// across all four web-view file commands.
#[test]
fn all_four_commands_honor_cache_refresh_and_revoked_roots() {
    let engine = MockEngine::start("secret-token");
    let root_a = TempDir::new("p1-root-a");
    let root_b = TempDir::new("p1-root-b");
    let file_a = root_a.path().join("a.txt");
    let file_b = root_b.path().join("b.txt");
    std::fs::write(&file_a, b"alpha").unwrap();
    std::fs::write(&file_b, b"beta").unwrap();

    engine.set_roots("proj-1", vec![root_a.path().to_string_lossy().to_string()]);
    let cache = ProjectRootsCache::new();
    let sidecar = engine.sidecar();

    // First call starts SSE watcher; wait until connected, then prime cache.
    let _ = cache.roots_for_project(&sidecar, "proj-1").unwrap();
    wait_for_watcher(&cache);
    let _ = cache.roots_for_project(&sidecar, "proj-1").unwrap();
    let fetches_after_prime = engine.fetches();

    // All four commands succeed on root A and reuse the cached roots.
    assert_eq!(
        read_path_bytes_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1", 1024).unwrap(),
        b"alpha"
    );
    assert_eq!(
        path_kind_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1").unwrap(),
        "file"
    );
    assert!(validate_file_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1").is_ok());
    assert!(validate_reveal_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1").is_ok());
    assert_eq!(
        engine.fetches(),
        fetches_after_prime,
        "cached roots should be reused while SSE is connected"
    );

    // Project changes: revoke root A, attach root B, and emit SSE project event.
    let seq_before = cache.inner.lock().unwrap().invalidation_seq;
    engine.set_roots("proj-1", vec![root_b.path().to_string_lossy().to_string()]);
    engine.emit_project_event("proj-1", "updated");
    wait_for_invalidation(&cache, seq_before);

    // Revoked root A is refused across all four commands.
    assert!(read_path_bytes_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1", 1024).is_err());
    assert!(path_kind_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1").is_err());
    assert!(validate_file_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1").is_err());
    assert!(validate_reveal_for_project(&cache, &sidecar, &file_a.to_string_lossy(), "proj-1").is_err());

    // Newly attached root B succeeds across all four commands.
    assert_eq!(
        read_path_bytes_for_project(&cache, &sidecar, &file_b.to_string_lossy(), "proj-1", 1024).unwrap(),
        b"beta"
    );
    assert_eq!(
        path_kind_for_project(&cache, &sidecar, &file_b.to_string_lossy(), "proj-1").unwrap(),
        "file"
    );
    assert!(validate_file_for_project(&cache, &sidecar, &file_b.to_string_lossy(), "proj-1").is_ok());
    assert!(validate_reveal_for_project(&cache, &sidecar, &file_b.to_string_lossy(), "proj-1").is_ok());
}

/// Covers engine failure (HTTP 500, auth failure, unreachable engine) across all four commands.
#[test]
fn all_four_commands_fail_closed_on_engine_failure() {
    let engine = MockEngine::start("secret-token");
    let root = TempDir::new("p1-engine-fail");
    let file = root.path().join("doc.txt");
    std::fs::write(&file, b"content").unwrap();
    engine.set_roots("proj-1", vec![root.path().to_string_lossy().to_string()]);

    let cache = ProjectRootsCache::new_without_watcher();
    let sidecar = engine.sidecar();

    // 1. Engine returns HTTP 500.
    engine.set_fail_status(Some(500));
    assert!(read_path_bytes_for_project(&cache, &sidecar, &file.to_string_lossy(), "proj-1", 1024).is_err());
    assert!(path_kind_for_project(&cache, &sidecar, &file.to_string_lossy(), "proj-1").is_err());
    assert!(validate_file_for_project(&cache, &sidecar, &file.to_string_lossy(), "proj-1").is_err());
    assert!(validate_reveal_for_project(&cache, &sidecar, &file.to_string_lossy(), "proj-1").is_err());

    // 2. Wrong bearer token (HTTP 401).
    engine.set_fail_status(None);
    let wrong_token = SidecarInfo {
        port: sidecar.port,
        api_token: "wrong-token".to_string(),
        generation: 1,
    };
    assert!(read_path_bytes_for_project(&cache, &wrong_token, &file.to_string_lossy(), "proj-1", 1024).is_err());
    assert!(path_kind_for_project(&cache, &wrong_token, &file.to_string_lossy(), "proj-1").is_err());
    assert!(validate_file_for_project(&cache, &wrong_token, &file.to_string_lossy(), "proj-1").is_err());
    assert!(validate_reveal_for_project(&cache, &wrong_token, &file.to_string_lossy(), "proj-1").is_err());

    // 3. Engine unreachable (closed port).
    let dead_listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let dead_port = dead_listener.local_addr().unwrap().port();
    drop(dead_listener);
    let dead_sidecar = SidecarInfo {
        port: dead_port,
        api_token: "secret-token".to_string(),
        generation: 2,
    };
    assert!(read_path_bytes_for_project(&cache, &dead_sidecar, &file.to_string_lossy(), "proj-1", 1024).is_err());
    assert!(path_kind_for_project(&cache, &dead_sidecar, &file.to_string_lossy(), "proj-1").is_err());
    assert!(validate_file_for_project(&cache, &dead_sidecar, &file.to_string_lossy(), "proj-1").is_err());
    assert!(validate_reveal_for_project(&cache, &dead_sidecar, &file.to_string_lossy(), "proj-1").is_err());
}

#[test]
fn sse_resync_and_deleted_events_evict_cache() {
    let cache = ProjectRootsCache::new_without_watcher();
    {
        let mut state = cache.inner.lock().unwrap();
        state.entries.insert("p1".into(), vec!["/a".into()]);
        state.entries.insert("p2".into(), vec!["/b".into()]);
    }
    cache.apply_sse_data_for_test(r#"{"topic":"project","payload":{"action":"deleted","id":"p1"}}"#);
    {
        let state = cache.inner.lock().unwrap();
        assert!(!state.entries.contains_key("p1"));
        assert!(state.entries.contains_key("p2"));
    }
    cache.apply_sse_data_for_test(r#"{"topic":"resync","payload":{}}"#);
    assert!(cache.inner.lock().unwrap().entries.is_empty());
}

#[test]
fn in_flight_get_invalidated_by_project_event_refreshes_instead_of_caching_stale_roots() {
    let cache = ProjectRootsCache::new_without_watcher();
    let sidecar = SidecarInfo {
        port: 41001,
        api_token: "tok".into(),
        generation: 1,
    };
    cache.set_watcher_connected_for_test((sidecar.port, sidecar.generation), true);

    let mut calls = 0usize;
    let roots = cache
        .roots_for_project_with(&sidecar, "proj-1", |_sc, _pid| {
            calls += 1;
            if calls == 1 {
                // Simulate a project-change SSE event arriving while GET #1 is in flight.
                cache.apply_sse_data_for_test(
                    r#"{"topic":"project","payload":{"action":"updated","id":"proj-1"}}"#,
                );
                Ok(vec!["/stale-revoked-root".into()])
            } else {
                Ok(vec!["/fresh-root".into()])
            }
        })
        .expect("refresh after in-flight invalidation must succeed");

    assert_eq!(calls, 2, "stale GET must trigger a fresh re-fetch");
    assert_eq!(roots, vec!["/fresh-root".to_string()]);
    assert_eq!(
        cache.inner.lock().unwrap().entries.get("proj-1"),
        Some(&vec!["/fresh-root".to_string()]),
        "cache must hold only fresh roots, never stale in-flight roots"
    );
}

#[test]
fn in_flight_get_invalidated_by_sse_disconnect_never_caches_or_returns_stale_roots() {
    let cache = ProjectRootsCache::new_without_watcher();
    let sidecar = SidecarInfo {
        port: 41002,
        api_token: "tok".into(),
        generation: 1,
    };
    cache.set_watcher_connected_for_test((sidecar.port, sidecar.generation), true);

    let mut calls = 0usize;
    let roots = cache
        .roots_for_project_with(&sidecar, "proj-1", |_sc, _pid| {
            calls += 1;
            if calls == 1 {
                cache.set_watcher_connected_for_test((sidecar.port, sidecar.generation), false);
                Ok(vec!["/stale-root".into()])
            } else {
                Ok(vec!["/fresh-root".into()])
            }
        })
        .expect("refresh after SSE disconnect must succeed");

    assert_eq!(calls, 2);
    assert_eq!(roots, vec!["/fresh-root".to_string()]);
    assert!(
        cache.inner.lock().unwrap().entries.is_empty(),
        "must not cache when SSE watcher is disconnected"
    );
}

#[test]
fn response_from_obsolete_engine_endpoint_is_rejected() {
    let cache = ProjectRootsCache::new_without_watcher();
    let old_sidecar = SidecarInfo {
        port: 41003,
        api_token: "old-tok".into(),
        generation: 1,
    };
    let new_sidecar = SidecarInfo {
        port: 41004,
        api_token: "new-tok".into(),
        generation: 2,
    };
    cache.set_watcher_connected_for_test((old_sidecar.port, old_sidecar.generation), true);

    // While GET against old_sidecar is in flight, the engine restarts on new_sidecar.
    let err = cache
        .roots_for_project_with(&old_sidecar, "proj-1", |_sc, _pid| {
            cache.set_watcher_connected_for_test((new_sidecar.port, new_sidecar.generation), true);
            Ok(vec!["/obsolete-root".into()])
        })
        .unwrap_err();
    assert!(err.contains("changed"), "got {err}");
    assert!(
        cache.inner.lock().unwrap().entries.is_empty(),
        "obsolete endpoint response must not populate cache"
    );

    // Any subsequent call with the older generation is rejected immediately.
    let err = cache
        .roots_for_project_with(&old_sidecar, "proj-1", |_sc, _pid| {
            panic!("obsolete generation must be rejected before fetching");
        })
        .unwrap_err();
    assert!(err.contains("obsolete"), "got {err}");
}
