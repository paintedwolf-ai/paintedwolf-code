use super::*;
use super::{daemon::*, diagnostics::*, layout::*, logging::*, process::*, startup::*};
use crate::test_support::TempDir;
use std::{
    fs,
    io::BufReader,
    process::Command,
    time::{Duration, Instant},
};

#[test]
fn engine_stderr_rotates_without_a_process_restart() {
    let directory = crate::test_support::TempDir::new("continuous-engine-log");
    let path = directory.join("engine.log");
    let input = vec![b'x'; crate::diagnostic_log::LOG_MAX_BYTES as usize * 3 + 17];
    drain_engine_stderr(std::io::Cursor::new(input), Some(path.clone()));
    assert!(fs::metadata(&path).expect("current log").len() <= crate::diagnostic_log::LOG_MAX_BYTES);
    assert!(
        fs::metadata(path.with_extension("log.1"))
            .expect("previous log")
            .len()
            <= crate::diagnostic_log::LOG_MAX_BYTES
    );
    assert_eq!(fs::read(path).expect("latest output"), vec![b'x'; 17]);
}

#[test]
fn engine_graceful_stop_exceeds_the_engine_shutdown_budget() {
    let budget = shell_contract().shutdown_budget_seconds;
    assert!(
        GRACEFUL_STOP_TIMEOUT > Duration::from_secs(budget),
        "shell waits {:?} but the engine's ordered shutdown may take {budget}s; \
         a kill inside that window loses the clean-shutdown marker",
        GRACEFUL_STOP_TIMEOUT,
    );
}

#[test]
fn bundled_layout_uses_platform_resources_and_sidecar_name() {
    let temp = TempDir::new("bundled-layout");
    for (target_os, sidecar_name) in [("macos", "pw"), ("linux", "pw"), ("windows", "pw.exe")] {
        let root = temp.join(target_os);
        let executable = root.join("bin").join(if target_os == "windows" {
            "painted-wolf-code.exe"
        } else {
            "painted-wolf-code"
        });
        let sidecar = if target_os == "macos" {
            root.join("Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw")
        } else {
            root.join("bin").join(sidecar_name)
        };
        std::fs::create_dir_all(sidecar.parent().unwrap()).unwrap();
        let resources = root.join("native-resources");
        let marker = resources
            .join(BUNDLED_ENGINE_RESOURCES_DIR)
            .join(BUNDLED_ENGINE_MARKER);
        std::fs::create_dir_all(executable.parent().expect("executable parent"))
            .expect("create executable parent");
        std::fs::create_dir_all(marker.parent().expect("marker parent"))
            .expect("create engine marker parent");
        std::fs::write(&executable, b"app").expect("write app");
        std::fs::write(&sidecar, b"sidecar").expect("write sidecar");
        std::fs::write(&marker, b"schema").expect("write marker");

        let layout = bundled_engine_layout_from(&executable, &resources, target_os)
            .expect("resolve bundled layout");
        assert_eq!(layout.binary, sidecar);
        assert_eq!(
            layout.engine_root,
            resources.join(BUNDLED_ENGINE_RESOURCES_DIR)
        );
    }
}

#[test]
fn linux_package_layout_resolves_from_the_install_root() {
    use super::layout::linux_package_engine_layout;
    let root = TempDir::new("linux-package-engine-layout");
    assert!(linux_package_engine_layout(&root).is_none());
    std::fs::create_dir_all(root.join("bin")).expect("create bin");
    std::fs::create_dir_all(root.join("engine-root/schemas/oar")).expect("create schemas");
    std::fs::write(root.join("bin/pw"), b"engine").expect("write engine");
    std::fs::write(root.join("bin/pw-logs"), b"logs").expect("write log viewer");
    std::fs::write(root.join("engine-root/schemas/oar/oar.schema.json"), b"{}").expect("marker");
    let layout = linux_package_engine_layout(&root).expect("package layout");
    assert_eq!(layout.binary, root.join("bin/pw"));
    assert_eq!(layout.engine_root, root.join("engine-root"));
}

#[test]
fn bundled_layout_requires_resource_marker() {
    let temp = TempDir::new("bundled-layout-missing-marker");
    let executable = temp.join("bin/painted-wolf-code");
    let sidecar = temp.join("Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw");
    std::fs::create_dir_all(sidecar.parent().unwrap()).unwrap();
    let resources = temp.join("resources");
    std::fs::create_dir_all(executable.parent().expect("executable parent"))
        .expect("create executable parent");
    std::fs::create_dir_all(&resources).expect("create resources");
    std::fs::write(&executable, b"app").expect("write app");
    std::fs::write(&sidecar, b"sidecar").expect("write sidecar");

    assert!(bundled_engine_layout_from(&executable, &resources, "macos").is_none());
}

#[test]
fn presence_signature_is_url_safe_and_protocol_bound() {
    use ed25519_dalek::{Signature, Verifier};

    let state = SidecarState::new();
    let payload = "eyJjaGFsbGVuZ2VfaWQiOiJmaXh0dXJlIn0";
    let authenticator = "macos_user_presence";
    let encoded = state.sign_presence(payload, authenticator);
    let bytes = URL_SAFE_NO_PAD
        .decode(encoded)
        .expect("decode presence signature");
    let signature = Signature::from_slice(&bytes).expect("parse presence signature");
    let message = format!("painted-wolf-presence-v1\n{payload}\nauthenticator={authenticator}");

    state
        .presence_signing_key
        .verifying_key()
        .verify(message.as_bytes(), &signature)
        .expect("signature covers the host protocol message");
    assert!(state
        .presence_signing_key
        .verifying_key()
        .verify(
            format!("painted-wolf-presence-v1\n{payload}\nauthenticator=windows_user_presence")
                .as_bytes(),
            &signature,
        )
        .is_err());
}

#[test]
fn generate_api_token_is_url_safe_and_nonempty() {
    let token = generate_api_token();
    assert!(!token.is_empty());
    assert!(token
        .chars()
        .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_'));
}

#[test]
fn log_tail_survives_a_utf8_codepoint_split_at_the_byte_boundary() {
    let dir = TempDir::new("utf8-log-tail");
    let path = dir.path().join("engine.log");
    fs::write(&path, "🐺abc").expect("write engine log");

    let tail = read_log_tail(&path, 5).expect("read engine log tail");

    assert!(
        tail.ends_with("abc"),
        "tail lost valid log suffix: {tail:?}"
    );
    assert!(
        !tail.is_empty(),
        "split UTF-8 must not erase the diagnostic tail"
    );
}

#[test]
fn log_tail_returns_only_the_requested_suffix() {
    let dir = TempDir::new("bounded-log-tail");
    let path = dir.path().join("engine.log");
    fs::write(&path, "prefix\nlast").expect("write engine log");

    let tail = read_log_tail(&path, 4).expect("read engine log tail");

    assert_eq!(tail, "last");
}

#[test]
fn startup_protocol_accepts_ordered_records_from_the_spawned_child() {
    let record: StartupRecord = serde_json::from_str(
        r#"{"protocol":1,"sequence":2,"pid":4242,"kind":"ready","phase":"ready","elapsed_ms":15634,"port":64421}"#,
    )
    .expect("parse startup record");

    validate_startup_record(&record, 4242, 1).expect("validate startup record");
}

#[test]
fn startup_protocol_rejects_stale_pid_sequence_and_ready_without_port() {
    let valid_ready: StartupRecord = serde_json::from_str(
        r#"{"protocol":1,"sequence":4,"pid":4242,"kind":"ready","phase":"ready","elapsed_ms":10,"port":64421}"#,
    )
    .expect("parse valid ready startup record");
    validate_startup_record(&valid_ready, 4242, 3).expect("valid ready record must pass");

    // Change one validation axis at a time from the valid ready record.
    assert!(validate_startup_record(&valid_ready, 9999, 3).is_err(), "mismatched pid must fail");
    assert!(validate_startup_record(&valid_ready, 4242, 2).is_err(), "non-consecutive sequence must fail");

    let mut missing_port = valid_ready;
    missing_port.port = 0;
    assert!(validate_startup_record(&missing_port, 4242, 3).is_err(), "ready record without port must fail");
}

#[test]
fn startup_protocol_rejects_mixed_terminal_fields() {
    let ready_with_code: StartupRecord = serde_json::from_str(
        r#"{"protocol":1,"sequence":1,"pid":4242,"kind":"ready","phase":"ready","elapsed_ms":10,"port":64421,"code":"failed"}"#,
    )
    .expect("parse ready record");
    let failed_with_port: StartupRecord = serde_json::from_str(
        r#"{"protocol":1,"sequence":1,"pid":4242,"kind":"failed","phase":"providers","elapsed_ms":10,"port":64421,"code":"failed"}"#,
    )
    .expect("parse failed record");

    assert!(validate_startup_record(&ready_with_code, 4242, 0).is_err());
    assert!(validate_startup_record(&failed_with_port, 4242, 0).is_err());
}

#[test]
fn startup_protocol_reader_bounds_each_record() {
    let oversized = vec![b'x'; STARTUP_RECORD_MAX_BYTES + 1];
    let mut reader = BufReader::new(std::io::Cursor::new(oversized));
    let err = read_bounded_startup_line(&mut reader).expect_err("oversized startup record");
    assert_eq!(
        err,
        startup::StartupLineError::RecordTooLarge {
            max_bytes: STARTUP_RECORD_MAX_BYTES
        }
    );
}

#[cfg(unix)]
#[test]
fn startup_lifecycle_waits_for_ready_without_a_deadline() {
    let state = SidecarState::new();
    let script = r#"
printf '{"protocol":1,"sequence":1,"pid":%s,"kind":"phase","phase":"providers","elapsed_ms":18000}\n' "$$"
printf '{"protocol":1,"sequence":2,"pid":%s,"kind":"ready","phase":"ready","elapsed_ms":18100,"port":43123}\n' "$$"
exec sleep 1000000
"#;
    let mut child = Command::new("sh")
        .args(["-c", script])
        .stdout(Stdio::piped())
        .spawn()
        .expect("spawn protocol fixture");
    let pid = child.id();
    let stdout = child.stdout.take().expect("fixture stdout");
    *state.process.lock().unwrap() = Some(child);
    state.starting.store(true, Ordering::Release);
    let emitted = Mutex::new(Vec::new());

    let (closed, _exit_watch) = std::sync::mpsc::channel();
    let port = await_child_ready(&state, pid, stdout, closed, &|progress| {
        emitted.lock().unwrap().push(progress);
    })
    .expect("wait for protocol ready");

    assert_eq!(port, 43123);
    assert_eq!(
        emitted.lock().unwrap().last().map(|event| event.phase),
        Some(StartupPhase::Providers)
    );
    kill_child(&mut *state.process.lock().unwrap());
}

#[test]
fn cancel_marks_only_an_active_startup() {
    let state = SidecarState::new();
    assert!(!cancel_sidecar_start(&state));

    state.starting.store(true, Ordering::Release);
    assert!(cancel_sidecar_start(&state));
    assert!(state.cancel_start.load(Ordering::Acquire));
}

#[cfg(unix)]
#[test]
fn cancel_during_recv_timeout_prevents_ready_port_and_ready_blocks_late_cancel() {
    // Order 1: cancel arrives after the loop checked cancel_start and before Ready commits.
    let state = SidecarState::new();
    let script = r#"
printf '{"protocol":1,"sequence":1,"pid":%s,"kind":"ready","phase":"ready","elapsed_ms":20,"port":43124}\n' "$$"
exec sleep 1000000
"#;
    let mut child = Command::new("sh")
        .args(["-c", script])
        .stdout(Stdio::piped())
        .spawn()
        .expect("spawn race fixture");
    let pid = child.id();
    let stdout = child.stdout.take().expect("fixture stdout");
    *state.process.lock().unwrap() = Some(child);
    state.starting.store(true, Ordering::Release);

    let (closed, _exit_watch) = std::sync::mpsc::channel();
    let result =
        startup::await_child_ready_with_hook(&state, pid, stdout, closed, &|_| {}, &|| {
            assert!(cancel_sidecar_start(&state));
        });
    kill_child(&mut *state.process.lock().unwrap());
    assert!(
        matches!(result, Err(SidecarStartError::Cancelled(_))),
        "cancellation winning before Ready must not return a port, got {result:?}"
    );

    // Order 2: Ready wins first; a subsequent cancel_sidecar_start must return false.
    let state2 = SidecarState::new();
    let ready_script = r#"
printf '{"protocol":1,"sequence":1,"pid":%s,"kind":"ready","phase":"ready","elapsed_ms":10,"port":43125}\n' "$$"
exec sleep 1000000
"#;
    let mut child2 = Command::new("sh")
        .args(["-c", ready_script])
        .stdout(Stdio::piped())
        .spawn()
        .expect("spawn ready fixture");
    let pid2 = child2.id();
    let stdout2 = child2.stdout.take().expect("fixture stdout");
    *state2.process.lock().unwrap() = Some(child2);
    state2.starting.store(true, Ordering::Release);

    let (closed2, _exit_watch2) = std::sync::mpsc::channel();
    let port = await_child_ready(&state2, pid2, stdout2, closed2, &|_| {})
        .expect("ready wins when no cancel occurred");
    assert_eq!(port, 43125);
    assert!(
        !cancel_sidecar_start(&state2),
        "cancel after Ready has won must return false"
    );
    kill_child(&mut *state2.process.lock().unwrap());
}

#[test]
fn attach_only_reports_missing_daemon_instead_of_spawning() {
    let dir = TempDir::new("attach");
    let err = attach_or_explain(dir.path()).expect_err("attach without daemon");
    assert!(
        matches!(err, SidecarStartError::EngineNotStarted(_)),
        "attach-only must name its own code, not fall through to failed: {err:?}"
    );
}

#[test]
fn full_debug_logging_sets_only_main_switch() {
    let mut cmd = Command::new("true");
    apply_full_debug_logging_env(&mut cmd);

    let envs: Vec<(String, Option<String>)> = cmd
        .get_envs()
        .map(|(key, value)| {
            (
                key.to_string_lossy().into_owned(),
                value.map(|value| value.to_string_lossy().into_owned()),
            )
        })
        .collect();
    assert_eq!(
        envs,
        vec![("LYCAON_DEBUG_ALL".to_string(), Some("1".to_string()))],
        "the engine expands the main switch, so the shell sets no per-area switch"
    );
}

#[test]
fn full_debug_logging_reads_app_state_flag() {
    let dir = TempDir::new("debug-flag");
    let cfg = dir.path();

    assert!(!full_debug_logging_enabled_in(cfg));

    crate::app_state::apply_app_state_patch_at(
        cfg,
        &[(
            "debug".to_string(),
            serde_json::json!({"verboseMode": true}),
        )]
        .into_iter()
        .collect(),
    )
    .expect("write app state");
    assert!(!full_debug_logging_enabled_in(cfg));

    crate::app_state::apply_app_state_patch_at(
        cfg,
        &[(
            ("debug").to_string(),
            serde_json::json!({"fullDebugLogging": true}),
        )]
        .into_iter()
        .collect(),
    )
    .expect("write app state");
    assert!(full_debug_logging_enabled_in(cfg));
}

#[test]
fn stop_sidecar_clears_cached_token() {
    let state = SidecarState::new();
    state.publish_connection(8787, "secret".into());
    stop_sidecar(&state);
    assert!(state.connection.lock().unwrap().is_none());
    assert!(state.cached_info().is_none());
}

#[cfg(unix)]
struct SidecarGuard(std::sync::Arc<SidecarState>);

#[cfg(unix)]
impl Drop for SidecarGuard {
    fn drop(&mut self) {
        stop_sidecar(&self.0);
    }
}

#[cfg(unix)]
struct ChildGuard(Option<std::process::Child>);

#[cfg(unix)]
impl Drop for ChildGuard {
    fn drop(&mut self) {
        kill_child(&mut self.0);
    }
}

#[cfg(unix)]
#[test]
fn cached_info_never_mixes_port_token_and_generation_across_restarts() {
    let state = std::sync::Arc::new(SidecarState::new());
    let _guard = SidecarGuard(state.clone());
    let child = Command::new("sleep")
        .arg("30")
        .spawn()
        .expect("spawn live fixture child");
    *state.process.lock().unwrap() = Some(child);

    let done = std::sync::Arc::new(AtomicBool::new(false));
    let observed = std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0));
    let reader_state = state.clone();
    let reader_done = done.clone();
    let reader_observed = observed.clone();
    let reader = std::thread::spawn(move || {
        while !reader_done.load(Ordering::Acquire) {
            if let Some(info) = reader_state.cached_info() {
                reader_observed.fetch_add(1, Ordering::Relaxed);
                let expected_port = 40_000u16.wrapping_add((info.generation % 10_000) as u16);
                let expected_token = format!("tok-{}", info.generation);
                assert_eq!(
                    (info.port, info.api_token.as_str()),
                    (expected_port, expected_token.as_str()),
                    "cached_info returned mixed connection fields for generation {}",
                    info.generation,
                );
            }
        }
    });

    for _ in 0..20_000 {
        state.retire();
        let next_gen = state.generation.load(Ordering::Acquire) + 1;
        let port = 40_000u16.wrapping_add((next_gen % 10_000) as u16);
        let token = format!("tok-{next_gen}");
        let published = state.publish_connection(port, token);
        assert_eq!(published.generation, next_gen);
    }

    // Ensure the reader observes at least one published connection before stopping;
    // stop waiting if the reader panicked so join() surfaces its error.
    while observed.load(Ordering::Acquire) == 0 && !reader.is_finished() {
        std::thread::yield_now();
    }
    done.store(true, Ordering::Release);
    let join_result = reader.join();
    stop_sidecar(&state);
    join_result.expect("reader observed a consistent connection snapshot");
    assert!(
        observed.load(Ordering::Acquire) > 0,
        "reader must observe at least one published connection snapshot"
    );
}

#[test]
fn engine_command_keeps_the_api_token_out_of_the_environment() {
    let cmd = engine_command(
        Path::new("/opt/painted-wolf-code/bin/pw"),
        "presence-key",
        Path::new("/tmp/config"),
    );
    let envs: Vec<(String, Option<String>)> = cmd
        .get_envs()
        .map(|(k, v)| {
            (
                k.to_string_lossy().into_owned(),
                v.map(|v| v.to_string_lossy().into_owned()),
            )
        })
        .collect();
    // Removed explicitly, so an inherited value cannot reach the engine either.
    assert!(envs.contains(&("LYCAON_API_TOKEN".to_string(), None)));
    assert!(envs.contains(&(
        "LYCAON_API_TOKEN_STDIN".to_string(),
        Some("1".to_string())
    )));
}

#[test]
fn api_token_frame_leaves_the_control_stream_available() {
    let mut stream = Vec::new();
    write_api_token(&mut stream, "abc-DEF_123").expect("write token frame");
    stream.extend_from_slice(b"shutdown\n");
    assert_eq!(&stream[..4], &11u32.to_be_bytes());
    assert_eq!(&stream[4..15], b"abc-DEF_123");
    assert_eq!(&stream[15..], b"shutdown\n");
}

#[test]
fn api_token_frame_rejects_tokens_the_engine_refuses() {
    let limit = api_token_max_bytes();
    assert_eq!(limit, 512);
    assert!(write_api_token(Vec::new(), "").is_err());
    assert!(write_api_token(Vec::new(), "has space").is_err());
    assert!(write_api_token(Vec::new(), "line\n").is_err());

    let mut refused = Vec::new();
    assert!(write_api_token(&mut refused, &"x".repeat(limit + 1)).is_err());
    assert!(refused.is_empty());

    let at_limit = "x".repeat(limit);
    let mut accepted = Vec::new();
    write_api_token(&mut accepted, &at_limit).expect("full 512-byte token accepted");
    assert_eq!(&accepted[..4], &(limit as u32).to_be_bytes());
    assert_eq!(&accepted[4..], at_limit.as_bytes());
}

#[cfg(unix)]
#[test]
fn startup_diagnostics_child_takes_no_input_and_answers_on_stdout() {
    let dir = TempDir::new("startup-diagnostics-stdio");
    let mut guard = ChildGuard(Some(
        startup_diagnostics_command(Path::new("/usr/bin/true"), dir.path())
            .spawn()
            .expect("spawn diagnostics stand-in"),
    ));
    let child = guard.0.as_mut().expect("diagnostics child");

    assert!(child.stdin.is_none(), "the child gets no input channel");
    assert!(child.stdout.is_some(), "the bundle arrives over stdout");
    assert!(child.stderr.is_none(), "engine chatter is discarded");

    guard.0.take().expect("diagnostics child").wait().expect("wait for diagnostics stand-in");
}

#[test]
fn startup_diagnostics_stays_a_narrow_permitted_engine_command() {
    let dir = TempDir::new("startup-diagnostics");
    let cmd = startup_diagnostics_command(Path::new("/engine/pw"), dir.path());

    assert_eq!(cmd.get_program(), Path::new("/engine/pw").as_os_str());
    let args: Vec<String> = cmd
        .get_args()
        .map(|arg| arg.to_string_lossy().into_owned())
        .collect();
    assert_eq!(
        args,
        ["diagnostics", "startup-diagnostics"],
        "the shell runs the one diagnostics subcommand, never the engine itself"
    );
    let config_dir = cmd
        .get_envs()
        .find(|(key, _)| *key == std::ffi::OsStr::new("LYCAON_CONFIG_DIR"))
        .and_then(|(_, value)| value);
    assert_eq!(config_dir, Some(dir.path().as_os_str()));
}

#[cfg(unix)]
#[test]
fn kill_child_reaps_the_spawned_process() {
    let child = Command::new("sleep")
        .arg("30")
        .spawn()
        .expect("spawn test child");
    let pid = child.id() as i32;
    let mut slot = Some(child);

    kill_child(&mut slot);

    assert!(slot.is_none(), "kill_child must consume the handle");
    assert!(
        !is_pid_alive(pid),
        "child must be gone and reaped, not left as a zombie or an orphan"
    );
}

#[cfg(unix)]
#[test]
fn graceful_stop_writes_the_control_frame() {
    let mut guard = ChildGuard(Some(
        Command::new("sh")
            .args(["-c", "read line; test \"$line\" = shutdown"])
            .stdin(Stdio::piped())
            .spawn()
            .expect("spawn control fixture"),
    ));
    let child = guard.0.as_mut().expect("control fixture");

    assert!(request_graceful_stop(child));
    assert!(guard.0.take().expect("control fixture").wait().expect("wait for control fixture").success());
}

/// Stands in for `launch_sidecar_locked`: a child whose output the shell holds
/// open, registered for supervision and published as running. A script must
/// end in one process (`exec`): dash forks a trailing command, and a forked
/// grandchild would hold the output open after the engine is killed.
#[cfg(unix)]
fn launch_fixture(state: &SidecarState, script: &str) -> Result<SidecarInfo, SidecarStartError> {
    let mut child = Command::new("sh")
        .args(["-c", script])
        .stdout(Stdio::piped())
        .spawn()
        .map_err(|err| SidecarStartError::Failed(err.to_string()))?;
    let stdout = child.stdout.take().expect("fixture stdout");
    *state.process.lock().unwrap() = Some(child);
    let (closed, exit_watch) = std::sync::mpsc::channel::<()>();
    std::thread::spawn(move || {
        let _closed = closed;
        let _ = std::io::copy(&mut BufReader::new(stdout), &mut std::io::sink());
    });
    let info = state.publish_connection(43123, "fixture".into());
    let _ = state.watches.send(supervisor::ExitWatch {
        generation: info.generation,
        closed: exit_watch,
    });
    state.publish(supervisor::EngineState::Running {
        generation: info.generation,
    });
    Ok(info)
}

#[cfg(unix)]
const FAST_RESTARTS: supervisor::RestartPolicy = supervisor::RestartPolicy {
    // Every crash a test causes stays inside the window however slowly it runs.
    crash_window: Duration::MAX,
    delays: &[Duration::from_millis(10), Duration::from_millis(10)],
};

/// Supervises `state` on its own thread and records every published state.
#[cfg(unix)]
fn supervised<R>(state: &std::sync::Arc<SidecarState>, relaunch: R) -> std::sync::Arc<Mutex<Vec<supervisor::EngineState>>>
where
    R: Fn(&SidecarState) -> Result<SidecarInfo, SidecarStartError> + Send + 'static,
{
    let published = std::sync::Arc::new(Mutex::new(Vec::new()));
    let sink = published.clone();
    state.observe(Box::new(move |engine| sink.lock().unwrap().push(engine.clone())));
    let watches = state.take_exit_watches().expect("exit watches");
    let supervised = state.clone();
    std::thread::spawn(move || supervisor::supervise(&supervised, watches, &FAST_RESTARTS, relaunch));
    published
}

#[cfg(unix)]
fn wait_until(ready: impl Fn() -> bool) {
    while !ready() {
        std::thread::sleep(Duration::from_millis(10));
    }
}

#[cfg(unix)]
fn kill_engine(state: &SidecarState) -> i32 {
    let pid = state.process.lock().unwrap().as_ref().expect("running engine").id() as i32;
    unsafe { libc::kill(pid, libc::SIGKILL) };
    pid
}

#[cfg(unix)]
#[test]
fn an_engine_killed_mid_session_is_reaped_reported_and_replaced() {
    let state = std::sync::Arc::new(SidecarState::new());
    let _guard = SidecarGuard(state.clone());
    let published = supervised(&state, |state| launch_fixture(state, "exec sleep 1000000"));
    launch_fixture(&state, "exec sleep 1000000").expect("first engine");

    let first = kill_engine(&state);
    // Reaping retires the old generation; the replacement takes the next one.
    wait_until(|| {
        matches!(state.engine_state(), supervisor::EngineState::Running { generation } if generation > 1)
    });

    assert!(!is_pid_alive(first), "the exited engine must be reaped, not left a zombie");
    let restarting = published.lock().unwrap().iter().find_map(|engine| match engine {
        supervisor::EngineState::Restarting { exit, attempt } => Some((exit.clone(), *attempt)),
        _ => None,
    });
    let (exit, attempt) = restarting.expect("a restarting state was published");
    assert_eq!(exit.signal, Some(libc::SIGKILL));
    assert_eq!(exit.description, "was killed by signal 9 (SIGKILL)");
    assert_eq!(attempt, 1);
    assert_eq!(state.cached_info().map(|info| info.port), Some(43123));
    stop_sidecar(&state);
}

#[cfg(unix)]
#[test]
fn an_intentional_stop_is_not_answered_as_a_crash() {
    let state = std::sync::Arc::new(SidecarState::new());
    let _guard = SidecarGuard(state.clone());
    let relaunches = std::sync::Arc::new(AtomicU64::new(0));
    let counted = relaunches.clone();
    let published = supervised(&state, move |state| {
        counted.fetch_add(1, Ordering::AcqRel);
        launch_fixture(state, "exec sleep 1000000")
    });
    launch_fixture(&state, "exec sleep 1000000").expect("engine");

    stop_sidecar(&state);
    assert_eq!(state.engine_state(), supervisor::EngineState::Idle);

    // The supervisor answers exits in launch order, so once a later engine's
    // crash is answered the stopped engine's exit has been handled too.
    launch_fixture(&state, "exec sleep 1000000").expect("second engine");
    kill_engine(&state);
    wait_until(|| relaunches.load(Ordering::Acquire) > 0);
    assert_eq!(relaunches.load(Ordering::Acquire), 1, "the stopped engine was relaunched too");
    let restarts = published
        .lock()
        .unwrap()
        .iter()
        .filter(|engine| matches!(engine, supervisor::EngineState::Restarting { .. }))
        .count();
    assert_eq!(restarts, 1, "an engine stopped on request was reported as crashed");
    stop_sidecar(&state);
}

#[cfg(unix)]
#[test]
fn an_engine_that_keeps_exiting_stops_being_restarted() {
    let state = std::sync::Arc::new(SidecarState::new());
    let _guard = SidecarGuard(state.clone());
    let published = supervised(&state, |state| launch_fixture(state, "exit 3"));
    launch_fixture(&state, "exit 3").expect("engine");

    wait_until(|| {
        matches!(state.engine_state(), supervisor::EngineState::Stopped { .. })
    });

    let restarts = published
        .lock()
        .unwrap()
        .iter()
        .filter(|engine| matches!(engine, supervisor::EngineState::Restarting { .. }))
        .count();
    assert_eq!(restarts, FAST_RESTARTS.delays.len());
    let supervisor::EngineState::Stopped { exit, failure, .. } = state.engine_state() else {
        unreachable!();
    };
    assert_eq!((exit.code, failure), (Some(3), None));
    assert!(state.cached_info().is_none(), "a stopped engine must not hand out credentials");
}

#[cfg(unix)]
#[test]
fn a_replacement_that_cannot_start_stops_with_its_reason() {
    let state = std::sync::Arc::new(SidecarState::new());
    let _guard = SidecarGuard(state.clone());
    supervised(&state, |_| {
        Err(SidecarStartError::StoreLocked("another engine is already serving this store".into()))
    });
    launch_fixture(&state, "exec sleep 1000000").expect("engine");

    kill_engine(&state);
    wait_until(|| {
        matches!(state.engine_state(), supervisor::EngineState::Stopped { .. })
    });

    assert_eq!(
        state.engine_state(),
        supervisor::EngineState::Stopped {
            exit: supervisor::EngineExit {
                code: None,
                signal: Some(libc::SIGKILL),
                description: "was killed by signal 9 (SIGKILL)".into(),
            },
            failure: Some("another engine is already serving this store".into()),
            restart_required: false,
        }
    );
}

#[test]
fn crashes_outside_the_window_are_forgotten() {
    let state = SidecarState::new();
    let window = Duration::from_secs(60);
    let start = Instant::now();
    assert_eq!(state.record_crash(start, window), 1);
    assert_eq!(state.record_crash(start + Duration::from_secs(30), window), 2);
    assert_eq!(state.record_crash(start + Duration::from_secs(80), window), 2);
}

#[test]
fn engine_state_wire_shape_matches_den() {
    let restarting = supervisor::EngineState::Restarting {
        exit: supervisor::EngineExit {
            code: None,
            signal: Some(9),
            description: "was killed by signal 9 (SIGKILL)".into(),
        },
        attempt: 1,
    };
    assert_eq!(
        serde_json::to_value(&restarting).expect("serialize"),
        serde_json::json!({
            "state": "restarting",
            "exit": { "signal": 9, "description": "was killed by signal 9 (SIGKILL)" },
            "attempt": 1,
        })
    );
    assert_eq!(
        serde_json::to_value(supervisor::EngineState::Running { generation: 4 }).expect("serialize"),
        serde_json::json!({ "state": "running", "generation": 4 })
    );
    assert_eq!(
        serde_json::to_value(supervisor::EngineState::Idle).expect("serialize"),
        serde_json::json!({ "state": "idle" })
    );
}

#[test]
fn the_engine_log_records_unexpected_exits_and_nothing_else() {
    let exit = supervisor::EngineExit {
        code: None,
        signal: Some(9),
        description: "was killed by signal 9 (SIGKILL)".into(),
    };
    // An exit the supervisor answers is logged with its cause; a healthy or idle engine logs nothing.
    let restarting = supervisor::EngineState::Restarting { exit: exit.clone(), attempt: 2 };
    assert_eq!(
        supervisor::log_event(&restarting),
        Some(supervisor::LogEvent::Restarting {
            description: &exit.description,
            attempt: 2,
        })
    );
    assert!(supervisor::log_line(&restarting).expect("a restart is logged").ends_with('\n'));
    let gave_up = supervisor::EngineState::Stopped { exit: exit.clone(), failure: None, restart_required: false };
    assert_eq!(
        supervisor::log_event(&gave_up),
        Some(supervisor::LogEvent::StoppedAfterRepeatedExits {
            description: &exit.description,
        })
    );
    let refused = supervisor::EngineState::Stopped { exit: exit.clone(), failure: Some("store locked".into()), restart_required: false };
    assert_eq!(
        supervisor::log_event(&refused),
        Some(supervisor::LogEvent::StoppedReplacementFailed {
            failure: "store locked",
        })
    );
    assert!(supervisor::log_event(&supervisor::EngineState::Idle).is_none());
    assert!(supervisor::log_event(&supervisor::EngineState::Running { generation: 1 }).is_none());
    assert!(supervisor::log_line(&supervisor::EngineState::Idle).is_none());
    assert!(supervisor::log_line(&supervisor::EngineState::Running { generation: 1 }).is_none());
}


#[cfg(unix)]
#[test]
fn a_package_replacement_stops_automatic_recovery_with_restart_required() {
    let state = std::sync::Arc::new(SidecarState::new());
    let _guard = SidecarGuard(state.clone());
    supervised(&state, |_| Err(SidecarStartError::DesktopRestartRequired("package changed".into())));
    launch_fixture(&state, "exec sleep 1000000").expect("engine");
    kill_engine(&state);
    wait_until(|| matches!(state.engine_state(), supervisor::EngineState::Stopped { restart_required: true, .. }));
    assert!(state.cached_info().is_none());
}
#[test]
fn custody_failures_keep_distinct_startup_tags() {
    for (failure, code) in [
        (
            SidecarStartError::CredentialVaultCustodianUnavailable("preserved".into()),
            "credential_vault_custodian_unavailable",
        ),
        (
            SidecarStartError::CredentialVaultCustodianAbsent("preserved".into()),
            "credential_vault_custodian_absent",
        ),
        (
            SidecarStartError::CredentialVaultLauncherRefused("preserved".into()),
            "credential_vault_launcher_refused",
        ),
        (
            SidecarStartError::CredentialVaultIdentityMissing("preserved".into()),
            "credential_vault_identity_missing",
        ),
    ] {
        assert_eq!(failure.message(), "preserved");
        let serialized = serde_json::to_value(failure).expect("startup failure");
        assert_eq!(serialized["code"], code);
        assert_eq!(serialized["message"], "preserved");
    }
}
