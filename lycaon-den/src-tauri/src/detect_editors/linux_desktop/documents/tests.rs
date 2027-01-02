use super::*;
use crate::test_support::TempDir;
use std::os::unix::fs::PermissionsExt;

/// A `flatpak` stand-in that records each argv and answers `document-export`
/// from its `mode` file: `print` writes `stdout`, `refuse` fails, `hang` waits.
struct Flatpak {
    dir: TempDir,
}

impl Flatpak {
    fn new(mode: &str, stdout: &[u8]) -> Self {
        use std::io::Write;
        use std::process::{Command, Stdio};

        let dir = TempDir::new("flatpak-documents");
        let program = dir.join("flatpak");
        let script = "#!/bin/sh\n\
             dir=$(dirname \"$0\")\n\
             printf '%s\\037' \"$@\" >> \"$dir/calls\"\n\
             printf '\\n' >> \"$dir/calls\"\n\
             [ \"$1\" = document-unexport ] && exit 0\n\
             case $(cat \"$dir/mode\") in\n\
             print) cat \"$dir/stdout\";;\n\
             refuse) echo 'app id is not allowed' >&2; exit 1;;\n\
             refuse-large) dd if=/dev/zero bs=1024 count=128 2>/dev/null | tr '\\0' 'e' >&2; exit 1;;\n\
             stdout-large) dd if=/dev/zero bs=1024 count=128 2>/dev/null | tr '\\0' 'o'; exit 0;;\n\
             orphan-hang) sleep 30 & echo $! > \"$dir/bg.pid\"; exec sleep 30;;\n\
             orphan-exit) sleep 30 & echo $! > \"$dir/bg.pid\"; cat \"$dir/stdout\"; exit 0;;\n\
             hang) exec sleep 30;;\n\
             esac\n";
        // Write and chmod the executable script in a short-lived child so this multithreaded
        // test process never holds a writable fd to the script inode across concurrent forks (ETXTBSY).
        let mut writer = Command::new("/bin/sh")
            .args(["-c", "cat > \"$1\" && chmod 0700 \"$1\"", "--"])
            .arg(&program)
            .stdin(Stdio::piped())
            .spawn()
            .unwrap();
        writer.stdin.take().unwrap().write_all(script.as_bytes()).unwrap();
        assert!(writer.wait().unwrap().success());
        std::fs::write(dir.join("mode"), mode).unwrap();
        std::fs::write(dir.join("stdout"), stdout).unwrap();
        Self { dir }
    }

    fn program(&self) -> PathBuf {
        self.dir.join("flatpak")
    }

    fn calls(&self) -> Vec<Vec<String>> {
        std::fs::read_to_string(self.dir.join("calls"))
            .unwrap_or_default()
            .lines()
            .map(|line| line.split('\u{1f}').filter(|word| !word.is_empty()).map(String::from).collect())
            .collect()
    }
}

impl Drop for Flatpak {
    fn drop(&mut self) {
        if let Ok(pid_text) = std::fs::read_to_string(self.dir.join("bg.pid")) {
            if let Ok(pid) = pid_text.trim().parse::<libc::pid_t>() {
                unsafe {
                    libc::kill(pid, libc::SIGKILL);
                }
            }
        }
    }
}

const APP: &str = "com.visualstudio.code";

#[test]
fn the_launcher_exports_the_exact_original_path_for_the_selected_app() {
    let original = Path::new("/outside/project/notes é.txt");
    let flatpak = Flatpak::new("print", "/run/user/1000/doc/Ab_c-1/notes é.txt\n".as_bytes());
    let export = export(&flatpak.program(), original, APP).unwrap();
    assert_eq!(export.path, Path::new("/run/user/1000/doc/Ab_c-1/notes é.txt"));
    assert_eq!(
        flatpak.calls(),
        vec![vec![
            "document-export", "--unique", "--transient", "--allow-read", "--allow-write",
            "--app=com.visualstudio.code", "--", "/outside/project/notes é.txt",
        ]]
    );
    export.retain();
    assert_eq!(flatpak.calls().len(), 1, "a retained grant is not removed");
}

#[test]
fn an_unused_grant_is_removed_by_its_document_id() {
    let flatpak = Flatpak::new("print", b"/run/user/1000/doc/QoJN_PMvva1bFhLA1_AVcQ/project\n");
    drop(export(&flatpak.program(), Path::new("/outside/project"), APP).unwrap());
    assert_eq!(flatpak.calls()[1], vec!["document-unexport", "--doc-id", "QoJN_PMvva1bFhLA1_AVcQ"]);
}

#[test]
fn refusal_and_silence_are_errors_not_the_original_path() {
    let refused = Flatpak::new("refuse", b"");
    let error = export(&refused.program(), Path::new("/outside/a.txt"), APP).err().unwrap();
    assert!(
        matches!(error, DocumentExportError::Refused { ref stderr } if !stderr.is_empty()),
        "{error}"
    );

    let silent = Flatpak::new("hang", b"");
    let error = export_within(&silent.program(), Path::new("/outside/a.txt"), APP, Duration::from_millis(300)).err().unwrap();
    assert_eq!(error, DocumentExportError::TimedOut);

    let missing = Path::new("/nonexistent/paintedwolf/flatpak");
    assert!(export(missing, Path::new("/outside/a.txt"), APP).is_err());
    assert!(export(&refused.program(), Path::new("relative.txt"), APP).is_err());
}

#[test]
fn only_an_export_of_the_same_name_under_a_document_id_is_accepted() {
    let original = Path::new("/outside/a é.txt");
    for stdout in [
        &b""[..],
        b"relative/doc/abc/a \xc3\xa9.txt\n",
        b"/run/user/1000/doc/abc/other.txt\n",
        b"/run/user/1000/doc/../a \xc3\xa9.txt\n",
        b"/run/user/1000/doc/a b/a \xc3\xa9.txt\n",
        b"/abc/a \xc3\xa9.txt\n",
        b"/run/user/1000/doc/abc/a \xc3\xa9.txt\n/second\n",
    ] {
        assert!(exported_path(stdout.to_vec(), original).is_err(), "{:?}", String::from_utf8_lossy(stdout));
    }
    assert_eq!(
        exported_path(b"/run/user/1000/doc/abc/a \xc3\xa9.txt".to_vec(), original).unwrap(),
        (PathBuf::from("/run/user/1000/doc/abc/a é.txt"), "abc".to_string())
    );
}

#[test]
fn large_child_output_drains_without_timing_out_and_keeps_the_size_limit() {
    let noisy_refusal = Flatpak::new("refuse-large", b"");
    let refused = export_within(
        &noisy_refusal.program(),
        Path::new("/outside/a.txt"),
        APP,
        Duration::from_secs(2),
    )
    .err()
    .expect("large stderr refusal must fail as refused");
    match refused {
        DocumentExportError::Refused { stderr } => {
            assert_eq!(stderr.len(), OUTPUT_LIMIT);
        }
        other => panic!("expected Refused with bounded stderr, got {other:?}"),
    }

    let noisy_stdout = Flatpak::new("stdout-large", b"");
    let invalid = export_within(
        &noisy_stdout.program(),
        Path::new("/outside/a.txt"),
        APP,
        Duration::from_secs(2),
    )
    .err()
    .expect("large stdout must fail as invalid output");
    assert!(
        matches!(invalid, DocumentExportError::InvalidOutput(_)),
        "expected InvalidOutput for oversized stdout, got {invalid:?}"
    );
}

#[test]
fn try_wait_error_stops_and_reaps_the_child() {
    let child = Command::new("sleep")
        .arg("30")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn child");
    let pid = child.id() as libc::pid_t;

    let error = wait_with_pipes(child, Duration::from_secs(2), |_| {
        Err(std::io::Error::other("simulated wait error"))
    })
    .err()
    .expect("try_wait error must fail");
    assert!(
        matches!(error, DocumentExportError::Unavailable(_)),
        "expected Unavailable on try_wait error, got {error:?}"
    );
    let alive = unsafe { libc::kill(pid, 0) == 0 };
    assert!(!alive, "child pid {pid} must be stopped and reaped after try_wait error");
}

#[test]
fn pipe_held_open_by_background_child_does_not_block_past_deadline() {
    for mode in ["orphan-hang", "orphan-exit"] {
        let holder = Flatpak::new(mode, b"/run/user/1000/doc/abc/a.txt\n");
        let error = export_within(
            &holder.program(),
            Path::new("/outside/a.txt"),
            APP,
            Duration::from_millis(250),
        )
        .err()
        .expect("pipe held past deadline must time out");
        assert_eq!(error, DocumentExportError::TimedOut, "mode={mode}");
        let bg_pid: libc::pid_t = std::fs::read_to_string(holder.dir.join("bg.pid"))
            .expect("background holder pid recorded")
            .trim()
            .parse()
            .expect("valid background holder pid");
        let still_holding_pipe = unsafe { libc::kill(bg_pid, 0) == 0 };
        assert!(
            still_holding_pipe,
            "mode={mode} returned only after the background pipe holder exited"
        );
    }
}
