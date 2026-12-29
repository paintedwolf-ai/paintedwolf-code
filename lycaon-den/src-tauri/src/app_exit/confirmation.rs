//! Read shared host work facts before the explicit user exit transaction preserves resources.
use serde::{Deserialize, Serialize};
use std::path::Path;
use std::time::Duration;
use tauri::{AppHandle, Emitter, Manager, WebviewWindow};

#[cfg(target_os = "linux")]
#[path = "confirmation/linux.rs"]
mod dialog;
#[cfg(not(target_os = "linux"))]
#[path = "confirmation/native.rs"]
mod dialog;

#[cfg(target_os = "macos")]
pub(super) fn verify_macos_quit_dialog_on_main_thread() {
    dialog::verify_macos_quit_dialog_on_main_thread();
}

pub(super) const TITLE: &str = "Quit Painted Wolf Code?";
pub(super) const QUIT: &str = "Quit";
pub(super) const CANCEL: &str = "Cancel";
pub(super) const KEEP_WORKING: &str = "Keep working";
pub(super) const DONT_ASK_AGAIN: &str = "Don't ask again";
pub(super) const OPEN_RUNNING: &str = "Open Running";
const QUIT_PREFERENCES_FILE: &str = "quit-preferences.json";
const MAX_POWER_RESPONSE_BYTES: usize = 64 * 1024;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Choice {
    Quit { dont_ask_again: bool },
    OpenRunning,
    KeepWorking,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum DialogAction {
    Quit,
    OpenRunning,
    Cancel,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct DialogButton {
    pub label: &'static str,
    pub action: DialogAction,
    pub is_default: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct DialogSpec {
    pub title: &'static str,
    pub description: String,
    pub buttons: Vec<DialogButton>,
    pub dont_ask_again_label: Option<&'static str>,
}

pub(super) fn build_dialog_spec(prompt: &ConfirmationPrompt) -> DialogSpec {
    let mut buttons = Vec::with_capacity(3);
    buttons.push(DialogButton {
        label: prompt.confirm_label,
        action: DialogAction::Quit,
        is_default: false,
    });
    if let Some(open_label) = prompt.open_running_label {
        buttons.push(DialogButton {
            label: open_label,
            action: DialogAction::OpenRunning,
            is_default: false,
        });
    }
    buttons.push(DialogButton {
        label: prompt.cancel_label,
        action: DialogAction::Cancel,
        is_default: true,
    });
    DialogSpec {
        title: prompt.title,
        description: prompt.description.clone(),
        buttons,
        dont_ask_again_label: prompt.allow_dont_ask_again.then_some(DONT_ASK_AGAIN),
    }
}

pub(super) fn choice_for_action(
    action: DialogAction,
    dont_ask_again: bool,
    prompt: &ConfirmationPrompt,
) -> Choice {
    match action {
        DialogAction::Quit => Choice::Quit {
            dont_ask_again: prompt.allow_dont_ask_again && dont_ask_again,
        },
        DialogAction::OpenRunning if prompt.open_running_label.is_some() => Choice::OpenRunning,
        _ => Choice::KeepWorking,
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
pub(super) struct BackgroundCommandFact {
    #[serde(default)]
    pub process_id: String,
    #[serde(default)]
    pub project_id: String,
    #[serde(default)]
    pub project_name: String,
    #[serde(default)]
    pub session_id: String,
    #[serde(default)]
    pub session_title: String,
    #[serde(default)]
    pub command: String,
    #[serde(default)]
    pub ports: Vec<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
pub(super) struct WorkFacts {
    pub active_work_count: u64,
    #[serde(default)]
    pub background_processes: Vec<BackgroundCommandFact>,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct QuitPreferences {
    #[serde(default)]
    pub suppress_background_quit_warning: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct RunningCommandItem {
    pub command: String,
    pub ports: Vec<String>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct RunningCommandGroup {
    pub project_header: Option<String>,
    pub items: Vec<RunningCommandItem>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct ConfirmationPrompt {
    pub title: &'static str,
    pub description: String,
    pub confirm_label: &'static str,
    pub cancel_label: &'static str,
    pub has_background_commands: bool,
    pub allow_dont_ask_again: bool,
    pub open_running_label: Option<&'static str>,
    pub running_project_id: Option<String>,
    pub running_groups: Vec<RunningCommandGroup>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct ConfirmationResolution {
    pub approved: bool,
    pub open_running_project_id: Option<String>,
}

fn decode(raw: &[u8]) -> Result<WorkFacts, ()> {
    serde_json::from_slice::<WorkFacts>(raw).map_err(|_| ())
}

pub(super) async fn active_work(app: &AppHandle) -> Result<WorkFacts, ()> {
    let state = app.state::<crate::SidecarState>();
    let info = state.cached_info().ok_or(())?;
    let facts = fetch(&info).await?;
    let current = state.cached_info().ok_or(())?;
    if (current.port, current.generation, &current.api_token)
        != (info.port, info.generation, &info.api_token)
    {
        return Err(());
    }
    Ok(facts)
}

async fn fetch(info: &crate::sidecar::SidecarInfo) -> Result<WorkFacts, ()> {
    let client = crate::http_transport::client_builder()
        .no_proxy()
        .redirect(reqwest::redirect::Policy::none())
        .timeout(Duration::from_secs(3))
        .build()
        .map_err(|_| ())?;
    let mut response = client
        .get(format!("http://127.0.0.1:{}/v1/settings/power", info.port))
        .bearer_auth(&info.api_token)
        .send()
        .await
        .map_err(|_| ())?;
    if !response.status().is_success() {
        return Err(());
    }
    let mut raw = Vec::new();
    while let Some(chunk) = response.chunk().await.map_err(|_| ())? {
        if raw.len() + chunk.len() > MAX_POWER_RESPONSE_BYTES {
            return Err(());
        }
        raw.extend_from_slice(&chunk);
    }
    decode(&raw)
}

fn build_running_item(proc: &BackgroundCommandFact) -> RunningCommandItem {
    let trimmed = proc.command.trim();
    let command = if trimmed.is_empty() {
        "Background command".to_string()
    } else {
        trimmed.to_string()
    };
    let ports = proc
        .ports
        .iter()
        .map(|s| s.trim())
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .collect();
    RunningCommandItem { command, ports }
}

fn build_running_groups(procs: &[BackgroundCommandFact]) -> Vec<RunningCommandGroup> {
    let mut project_order: Vec<String> = Vec::new();
    for proc in procs {
        if !project_order.contains(&proc.project_id) {
            project_order.push(proc.project_id.clone());
        }
    }
    if project_order.len() <= 1 {
        return vec![RunningCommandGroup {
            project_header: None,
            items: procs.iter().map(build_running_item).collect(),
        }];
    }
    let mut groups = Vec::with_capacity(project_order.len());
    for project_id in &project_order {
        let group: Vec<&BackgroundCommandFact> = procs
            .iter()
            .filter(|p| &p.project_id == project_id)
            .collect();
        let heading = group
            .first()
            .and_then(|p| {
                let name = p.project_name.trim();
                if !name.is_empty() {
                    Some(name)
                } else {
                    let id = p.project_id.trim();
                    (!id.is_empty()).then_some(id)
                }
            })
            .unwrap_or("Project");
        groups.push(RunningCommandGroup {
            project_header: Some(heading.to_string()),
            items: group.into_iter().map(build_running_item).collect(),
        });
    }
    groups
}

fn format_running_item(item: &RunningCommandItem) -> String {
    if item.ports.is_empty() {
        format!("• {}", item.command)
    } else {
        format!("• {} ({})", item.command, item.ports.join(", "))
    }
}

fn format_running_groups(groups: &[RunningCommandGroup]) -> String {
    groups
        .iter()
        .map(|group| {
            let lines = group
                .items
                .iter()
                .map(format_running_item)
                .collect::<Vec<_>>()
                .join("\n");
            match &group.project_header {
                Some(heading) => format!("{heading}:\n{lines}"),
                None => lines,
            }
        })
        .collect::<Vec<_>>()
        .join("\n\n")
}

pub(super) fn plan_confirmation(
    facts: Result<&WorkFacts, ()>,
    suppress_background_warning: bool,
) -> Option<ConfirmationPrompt> {
    let Ok(facts) = facts else {
        return Some(ConfirmationPrompt {
            title: TITLE,
            description: "Painted Wolf Code could not check whether any tasks or background commands are still running. Quitting may stop work. You can keep working instead.".into(),
            confirm_label: QUIT,
            cancel_label: KEEP_WORKING,
            has_background_commands: false,
            allow_dont_ask_again: false,
            open_running_label: None,
            running_project_id: None,
            running_groups: Vec::new(),
        });
    };
    let effective_bg = if suppress_background_warning {
        &[][..]
    } else {
        facts.background_processes.as_slice()
    };
    if effective_bg.is_empty() {
        if facts.active_work_count == 0 {
            return None;
        }
        return Some(ConfirmationPrompt {
            title: TITLE,
            description: "Work is still in progress. Quitting now will interrupt it. You can keep working instead.".into(),
            confirm_label: QUIT,
            cancel_label: KEEP_WORKING,
            has_background_commands: false,
            allow_dont_ask_again: false,
            open_running_label: None,
            running_project_id: None,
            running_groups: Vec::new(),
        });
    }
    let count = effective_bg.len();
    let count_phrase = if count == 1 {
        "1 background command is running and will stop when Painted Wolf Code quits.".to_string()
    } else {
        format!(
            "{count} background commands are running and will stop when Painted Wolf Code quits."
        )
    };
    let intro = if facts.active_work_count > 0 {
        format!("Work is still in progress, and {count_phrase}")
    } else {
        count_phrase
    };
    let running_groups = build_running_groups(effective_bg);
    let command_list = format_running_groups(&running_groups);
    let description = format!(
        "{intro}\n\n{command_list}\n\nOpen the Running pane to inspect or stop background commands."
    );
    let running_project_id = effective_bg
        .first()
        .map(|p| p.project_id.trim().to_string())
        .filter(|id| !id.is_empty());
    Some(ConfirmationPrompt {
        title: TITLE,
        description,
        confirm_label: QUIT,
        cancel_label: CANCEL,
        has_background_commands: true,
        allow_dont_ask_again: true,
        open_running_label: Some(OPEN_RUNNING),
        running_project_id,
        running_groups,
    })
}

pub(super) fn load_quit_preferences(dir: &Path) -> QuitPreferences {
    let Ok(raw) = std::fs::read(dir.join(QUIT_PREFERENCES_FILE)) else {
        return QuitPreferences::default();
    };
    serde_json::from_slice::<QuitPreferences>(&raw).unwrap_or_default()
}

pub(super) fn save_quit_preferences(dir: &Path, prefs: &QuitPreferences) -> Result<(), String> {
    crate::config_dir::ensure_private_dir(dir).map_err(|e| e.to_string())?;
    let path = dir.join(QUIT_PREFERENCES_FILE);
    let tmp = dir.join(format!("quit-preferences.tmp-{}", uuid::Uuid::new_v4()));
    let raw = serde_json::to_vec_pretty(prefs).map_err(|e| e.to_string())?;
    if let Err(err) = std::fs::write(&tmp, &raw)
        .and_then(|()| crate::atomic_file::replace(&tmp, &path, true))
    {
        let _ = std::fs::remove_file(&tmp);
        return Err(err.to_string());
    }
    Ok(())
}

pub(super) fn resolve_choice(
    prompt: &ConfirmationPrompt,
    choice: Choice,
    prefs_dir: Option<&Path>,
) -> ConfirmationResolution {
    match choice {
        Choice::Quit { dont_ask_again } => {
            if dont_ask_again && prompt.allow_dont_ask_again {
                if let Some(dir) = prefs_dir {
                    let _ = save_quit_preferences(
                        dir,
                        &QuitPreferences {
                            suppress_background_quit_warning: true,
                        },
                    );
                }
            }
            ConfirmationResolution {
                approved: true,
                open_running_project_id: None,
            }
        }
        Choice::OpenRunning => ConfirmationResolution {
            approved: false,
            open_running_project_id: Some(
                prompt.running_project_id.clone().unwrap_or_default(),
            ),
        },
        Choice::KeepWorking => ConfirmationResolution {
            approved: false,
            open_running_project_id: None,
        },
    }
}

fn parent_label(windows: &[(String, bool)]) -> Option<&str> {
    let focused: Vec<_> = windows.iter().filter(|(_, focused)| *focused).collect();
    match focused.as_slice() {
        [window] => Some(window.0.as_str()),
        [] => windows
            .iter()
            .find(|(label, _)| label == "main")
            .map(|(label, _)| label.as_str()),
        _ => None,
    }
}

pub(super) fn parent_window(app: &AppHandle) -> Option<WebviewWindow> {
    let windows = app.webview_windows();
    let facts: Vec<_> = windows
        .iter()
        .map(|(label, window)| (label.clone(), window.is_focused().unwrap_or(false)))
        .collect();
    parent_label(&facts).and_then(|label| windows.get(label).cloned())
}

pub(super) async fn approve(parent: Option<WebviewWindow>, facts: Result<WorkFacts, ()>) -> bool {
    let prefs_dir = crate::config_dir::host_config_dir().ok();
    let suppress_bg = prefs_dir
        .as_deref()
        .map(load_quit_preferences)
        .unwrap_or_default()
        .suppress_background_quit_warning;
    let Some(prompt) = plan_confirmation(facts.as_ref().map_err(|_| ()), suppress_bg) else {
        return true;
    };
    let Some(parent) = parent else {
        return false;
    };
    if parent.show().is_err() {
        return false;
    }
    match dialog::show(&parent, &prompt).await {
        Ok(choice) => {
            let resolution = resolve_choice(&prompt, choice, prefs_dir.as_deref());
            if let Some(project_id) = resolution.open_running_project_id {
                let _ = parent.emit("app-exit-open-running", project_id);
            }
            resolution.approved
        }
        Err(error) => {
            eprintln!("Application exit confirmation could not open: {error}");
            false
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::test_support::TempDir;

    #[tokio::test]
    async fn work_observation_authenticates_and_refuses_failed_redirected_or_unbounded_responses() {
        use std::io::{Read, Write};
        for (status, body, expected) in [
            (
                "200 OK",
                r#"{"active_work_count":3}"#.to_string(),
                Ok(WorkFacts {
                    active_work_count: 3,
                    background_processes: Vec::new(),
                }),
            ),
            ("200 OK", "{}".to_string(), Err(())),
            ("401 Unauthorized", r#"{"active_work_count":0}"#.to_string(), Err(())),
            ("302 Found", r#"{"active_work_count":0}"#.to_string(), Err(())),
        ] {
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            let port = listener.local_addr().unwrap().port();
            let server = std::thread::spawn(move || {
                let (mut connection, _) = listener.accept().unwrap();
                let mut request = Vec::new();
                while !request.ends_with(b"\r\n\r\n") {
                    let mut byte = [0];
                    connection.read_exact(&mut byte).unwrap();
                    request.push(byte[0]);
                    assert!(request.len() < 8192);
                }
                let request = String::from_utf8(request).unwrap().to_ascii_lowercase();
                assert!(request.starts_with("get /v1/settings/power http/1.1\r\n"));
                assert!(request.contains("\r\nauthorization: bearer fixture-token\r\n"));
                let response = format!(
                    "HTTP/1.1 {status}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len()
                );
                let _ = connection.write_all(response.as_bytes());
            });
            let info = crate::sidecar::SidecarInfo {
                port,
                api_token: "fixture-token".into(),
                generation: 1,
            };
            assert_eq!(fetch(&info).await, expected);
            server.join().unwrap();
        }
    }

    #[tokio::test]
    async fn work_observation_accepts_large_valid_list_rejects_over_limit_and_refuses_live_redirect() {
        use std::io::{Read, Write};
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::sync::Arc;

        // Realistic valid JSON payload exceeding the old 4096-byte cap.
        let processes: Vec<serde_json::Value> = (0..30)
            .map(|idx| {
                serde_json::json!({
                    "process_id": format!("bg_{idx:03}"),
                    "project_id": format!("proj-{idx:03}"),
                    "project_name": format!("Project {idx:03}"),
                    "session_id": format!("session-{idx:03}"),
                    "session_title": format!("Development server session {idx:03}"),
                    "command": format!("cargo watch --exec 'run --port {}'", 8000 + idx),
                    "ports": [format!("127.0.0.1:{}", 8000 + idx)],
                })
            })
            .collect();
        let body = serde_json::json!({
            "active_work_count": 2,
            "background_processes": processes,
        })
        .to_string();
        assert!(body.len() > 4096, "fixture must exceed old 4096-byte cap");

        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let body_server = body.clone();
        let server = std::thread::spawn(move || {
            let (mut connection, _) = listener.accept().unwrap();
            let mut request = Vec::new();
            while !request.ends_with(b"\r\n\r\n") {
                let mut byte = [0];
                connection.read_exact(&mut byte).unwrap();
                request.push(byte[0]);
            }
            let response = format!(
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body_server}",
                body_server.len()
            );
            let _ = connection.write_all(response.as_bytes());
        });
        let info = crate::sidecar::SidecarInfo {
            port,
            api_token: "fixture-token".into(),
            generation: 1,
        };
        let facts = fetch(&info).await.expect("realistic running list must be accepted");
        assert_eq!(facts.active_work_count, 2);
        assert_eq!(facts.background_processes.len(), 30);
        server.join().unwrap();

        // Valid JSON right at MAX_POWER_RESPONSE_BYTES is accepted; +1 byte is rejected.
        let prefix = r#"{"active_work_count":1,"background_processes":[]}"#;
        let at_limit = format!(
            "{}{}",
            " ".repeat(MAX_POWER_RESPONSE_BYTES - prefix.len()),
            prefix
        );
        assert_eq!(at_limit.len(), MAX_POWER_RESPONSE_BYTES);
        let over_limit = format!(" {at_limit}");
        assert_eq!(over_limit.len(), MAX_POWER_RESPONSE_BYTES + 1);
        for (payload, expected) in [
            (
                at_limit,
                Ok(WorkFacts {
                    active_work_count: 1,
                    background_processes: Vec::new(),
                }),
            ),
            (over_limit, Err(())),
        ] {
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            let port = listener.local_addr().unwrap().port();
            let server = std::thread::spawn(move || {
                let (mut connection, _) = listener.accept().unwrap();
                let mut request = Vec::new();
                while !request.ends_with(b"\r\n\r\n") {
                    let mut byte = [0];
                    connection.read_exact(&mut byte).unwrap();
                    request.push(byte[0]);
                }
                let response = format!(
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{payload}",
                    payload.len()
                );
                let _ = connection.write_all(response.as_bytes());
            });
            let info = crate::sidecar::SidecarInfo {
                port,
                api_token: "fixture-token".into(),
                generation: 1,
            };
            assert_eq!(fetch(&info).await, expected);
            server.join().unwrap();
        }

        // Redirect with a live, usable target must be refused without contacting target.
        let target_listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let target_port = target_listener.local_addr().unwrap().port();
        let target_hit = Arc::new(AtomicBool::new(false));
        let target_hit_clone = target_hit.clone();
        let target_task = tokio::spawn(async move {
            use tokio::io::{AsyncReadExt, AsyncWriteExt};
            if let Ok((mut socket, _)) = target_listener.accept().await {
                target_hit_clone.store(true, Ordering::SeqCst);
                let mut buf = [0u8; 1024];
                let _ = socket.read(&mut buf).await;
                let ok_body = r#"{"active_work_count":0}"#;
                let ok_resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{ok_body}",
                    ok_body.len()
                );
                let _ = socket.write_all(ok_resp.as_bytes()).await;
            }
        });
        let redirect_listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let redirect_port = redirect_listener.local_addr().unwrap().port();
        let redirect_server = std::thread::spawn(move || {
            let (mut connection, _) = redirect_listener.accept().unwrap();
            let mut request = Vec::new();
            while !request.ends_with(b"\r\n\r\n") {
                let mut byte = [0];
                connection.read_exact(&mut byte).unwrap();
                request.push(byte[0]);
            }
            let response = format!(
                "HTTP/1.1 302 Found\r\nLocation: http://127.0.0.1:{target_port}/v1/settings/power\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
            );
            let _ = connection.write_all(response.as_bytes());
        });
        let redirect_info = crate::sidecar::SidecarInfo {
            port: redirect_port,
            api_token: "fixture-token".into(),
            generation: 1,
        };
        assert_eq!(fetch(&redirect_info).await, Err(()));
        redirect_server.join().unwrap();
        tokio::task::yield_now().await;
        target_task.abort();
        assert!(!target_hit.load(Ordering::SeqCst), "redirect target must never be contacted");
    }

    #[test]
    fn parent_is_the_initiating_owned_window_or_the_retained_main() {
        let windows = vec![("main".into(), false), ("peer".into(), true)];
        assert_eq!(parent_label(&windows), Some("peer"));
        assert_eq!(
            parent_label(&[("main".into(), false), ("peer".into(), false)]),
            Some("main")
        );
        assert_eq!(
            parent_label(&[("main".into(), true), ("peer".into(), true)]),
            None
        );
        assert_eq!(parent_label(&[("peer".into(), false)]), None);
        assert_eq!(parent_label(&[]), None);
    }

    #[test]
    fn only_explicit_idle_facts_bypass_the_choice() {
        let idle = WorkFacts {
            active_work_count: 0,
            background_processes: Vec::new(),
        };
        let active_fg = WorkFacts {
            active_work_count: 1,
            background_processes: Vec::new(),
        };
        assert_eq!(plan_confirmation(Ok(&idle), false), None);
        let fg_prompt = plan_confirmation(Ok(&active_fg), false).expect("active work prompts");
        let err_prompt = plan_confirmation(Err(()), false).expect("failed query prompts");
        assert!(!fg_prompt.has_background_commands);
        assert!(!fg_prompt.allow_dont_ask_again);
        assert_eq!(fg_prompt.cancel_label, KEEP_WORKING);
        assert!(!err_prompt.has_background_commands);
        assert!(!err_prompt.allow_dont_ask_again);
        assert_ne!(fg_prompt.description, err_prompt.description);
    }

    #[test]
    fn active_work_is_typed_and_independent_of_inhibitor_support_or_preference() {
        for raw in [
            br#"{"active_work_count":2,"supported":false,"keep_awake_while_working":false}"#
                .as_slice(),
            br#"{"active_work_count":2,"supported":true,"inhibiting":true}"#.as_slice(),
        ] {
            assert_eq!(
                decode(raw),
                Ok(WorkFacts {
                    active_work_count: 2,
                    background_processes: Vec::new(),
                })
            );
        }
        assert_eq!(
            decode(br#"{"active_work_count":0}"#),
            Ok(WorkFacts {
                active_work_count: 0,
                background_processes: Vec::new(),
            })
        );
        for raw in [
            b"{}".as_slice(),
            br#"{"active_work_count":-1}"#.as_slice(),
            br#"{"active_work_count":"0"}"#.as_slice(),
            br#"{"active_work_count":null}"#.as_slice(),
            b"bad".as_slice(),
        ] {
            assert_eq!(decode(raw), Err(()));
        }
    }

    #[test]
    fn background_commands_in_one_or_multiple_projects_are_listed_and_grouped() {
        let single_project = WorkFacts {
            active_work_count: 0,
            background_processes: vec![
                BackgroundCommandFact {
                    process_id: "bg_1".into(),
                    project_id: "proj-alpha".into(),
                    project_name: "Alpha".into(),
                    session_id: "s-1".into(),
                    session_title: "Chat 1".into(),
                    command: "python3 -m http.server 8000".into(),
                    ports: vec!["127.0.0.1:8000".into()],
                },
                BackgroundCommandFact {
                    process_id: "bg_2".into(),
                    project_id: "proj-alpha".into(),
                    project_name: "Alpha".into(),
                    session_id: "s-2".into(),
                    session_title: "Chat 2".into(),
                    command: "npm run watch".into(),
                    ports: Vec::new(),
                },
            ],
        };
        let prompt = plan_confirmation(Ok(&single_project), false).expect("background prompt");
        assert!(prompt.has_background_commands);
        assert!(prompt.allow_dont_ask_again);
        assert_eq!(prompt.confirm_label, QUIT);
        assert_eq!(prompt.cancel_label, CANCEL);
        assert_eq!(prompt.open_running_label, Some(OPEN_RUNNING));
        assert_eq!(prompt.running_project_id.as_deref(), Some("proj-alpha"));
        assert_eq!(
            prompt.running_groups,
            vec![RunningCommandGroup {
                project_header: None,
                items: vec![
                    RunningCommandItem {
                        command: "python3 -m http.server 8000".into(),
                        ports: vec!["127.0.0.1:8000".into()],
                    },
                    RunningCommandItem {
                        command: "npm run watch".into(),
                        ports: Vec::new(),
                    },
                ],
            }]
        );

        let multi_project = WorkFacts {
            active_work_count: 0,
            background_processes: vec![
                BackgroundCommandFact {
                    process_id: "bg_1".into(),
                    project_id: "proj-alpha".into(),
                    project_name: "Alpha".into(),
                    session_id: "s-1".into(),
                    session_title: "Chat 1".into(),
                    command: "python3 -m http.server 8000".into(),
                    ports: vec!["127.0.0.1:8000".into()],
                },
                BackgroundCommandFact {
                    process_id: "bg_2".into(),
                    project_id: "proj-beta".into(),
                    project_name: "Beta".into(),
                    session_id: "s-2".into(),
                    session_title: "Chat 2".into(),
                    command: "npm run dev".into(),
                    ports: vec!["127.0.0.1:5173".into()],
                },
            ],
        };
        let grouped = plan_confirmation(Ok(&multi_project), false).expect("grouped prompt");
        assert_eq!(
            grouped.running_groups,
            vec![
                RunningCommandGroup {
                    project_header: Some("Alpha".into()),
                    items: vec![RunningCommandItem {
                        command: "python3 -m http.server 8000".into(),
                        ports: vec!["127.0.0.1:8000".into()],
                    }],
                },
                RunningCommandGroup {
                    project_header: Some("Beta".into()),
                    items: vec![RunningCommandItem {
                        command: "npm run dev".into(),
                        ports: vec!["127.0.0.1:5173".into()],
                    }],
                },
            ]
        );
    }

    #[test]
    fn dont_ask_again_preference_persists_and_never_suppresses_foreground_work_or_failed_queries() {
        let dir = TempDir::new("quit-preferences-test");
        assert!(!load_quit_preferences(&dir).suppress_background_quit_warning);

        let bg_only = WorkFacts {
            active_work_count: 0,
            background_processes: vec![BackgroundCommandFact {
                process_id: "bg_1".into(),
                project_id: "proj-alpha".into(),
                project_name: "Alpha".into(),
                session_id: "s-1".into(),
                session_title: "Chat 1".into(),
                command: "python3 -m http.server 8000".into(),
                ports: vec!["127.0.0.1:8000".into()],
            }],
        };
        let prompt = plan_confirmation(Ok(&bg_only), false).expect("asks first time");
        let res = resolve_choice(
            &prompt,
            Choice::Quit {
                dont_ask_again: true,
            },
            Some(&dir),
        );
        assert!(res.approved);
        assert!(load_quit_preferences(&dir).suppress_background_quit_warning);

        // Once suppressed, background-only quit is silent.
        assert_eq!(plan_confirmation(Ok(&bg_only), true), None);

        // Foreground active work alongside background commands still prompts even when background warning is suppressed!
        let combined = WorkFacts {
            active_work_count: 1,
            background_processes: bg_only.background_processes.clone(),
        };
        let unsuppressed_combined =
            plan_confirmation(Ok(&combined), false).expect("combined prompt");
        assert!(unsuppressed_combined.has_background_commands);
        let suppressed_combined =
            plan_confirmation(Ok(&combined), true).expect("active work still prompts");
        assert!(!suppressed_combined.has_background_commands);
        assert!(!suppressed_combined.allow_dont_ask_again);
        assert_ne!(suppressed_combined.description, unsuppressed_combined.description);

        // Failed inventory query is never suppressed by the background-only preference.
        let failed = plan_confirmation(Err(()), true).expect("failed query still prompts");
        assert!(!failed.has_background_commands);
        assert!(!failed.allow_dont_ask_again);

        // Cancel and OpenRunning do not approve exit or persist the preference.
        let cancel_dir = TempDir::new("quit-preferences-cancel");
        let cancel_res = resolve_choice(&prompt, Choice::KeepWorking, Some(&cancel_dir));
        assert!(!cancel_res.approved);
        assert!(cancel_res.open_running_project_id.is_none());
        assert!(!load_quit_preferences(&cancel_dir).suppress_background_quit_warning);

        let open_res = resolve_choice(&prompt, Choice::OpenRunning, Some(&cancel_dir));
        assert!(!open_res.approved);
        assert_eq!(open_res.open_running_project_id.as_deref(), Some("proj-alpha"));
    }
}
