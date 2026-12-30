//! External applications leave the desktop's protected credential envelope.
use std::process::Command;

/// Install the credential boundary before any untrusted executable runs.
pub(crate) fn prepare(command: &mut Command) {
    #[cfg(target_os = "linux")]
    {
        use std::os::unix::process::CommandExt;
        unsafe {
            command.pre_exec(|| {
                if drop_groups() == 0 { Ok(()) } else { Err(std::io::Error::last_os_error()) }
            });
        }
    }
    #[cfg(not(target_os = "linux"))]
    let _ = command;
}

// These raw syscalls run only in the single-threaded child between fork and exec.
// No allocator, locks, environment lookup or arbitrary callback runs there.
#[cfg(target_os = "linux")]
unsafe fn drop_groups() -> libc::c_int {
    drop_groups_with(
        || libc::getgid(),
        |r, e, s| libc::syscall(libc::SYS_setresgid, r, e, s) as libc::c_int,
        |r, e, s| libc::syscall(libc::SYS_getresgid, r, e, s) as libc::c_int,
        || *libc::__errno_location() = libc::EPERM,
    )
}

#[cfg(target_os = "linux")]
fn drop_groups_with(
    getgid: impl FnOnce() -> libc::gid_t,
    setresgid: impl FnOnce(libc::gid_t, libc::gid_t, libc::gid_t) -> libc::c_int,
    getresgid: impl FnOnce(&mut libc::gid_t, &mut libc::gid_t, &mut libc::gid_t) -> libc::c_int,
    set_eperm: impl FnOnce(),
) -> libc::c_int {
    let gid = getgid();
    if setresgid(gid, gid, gid) != 0 {
        return -1;
    }
    let (mut real, mut effective, mut saved): (libc::gid_t, libc::gid_t, libc::gid_t) = (0, 0, 0);
    if getresgid(&mut real, &mut effective, &mut saved) != 0 {
        return -1;
    }
    if (real, effective, saved) != (gid, gid, gid) {
        set_eperm();
        return -1;
    }
    0
}

/// GIO's raw child-setup callback avoids a boxed Rust closure after fork.
#[cfg(target_os = "linux")]
pub(crate) unsafe extern "C" fn desktop_setup(_: *mut libc::c_void) {
    if drop_groups() != 0 {
        libc::_exit(126);
    }
}

#[cfg(all(test, target_os = "linux"))]
mod tests {
    use super::*;
    #[test]
    fn external_exec_keeps_only_the_real_group() {
        const MARKER: &str = "PW_CHILD_CREDENTIALS_TEST";
        if std::env::var_os(MARKER).is_some() {
            let (mut real, mut effective, mut saved): (libc::gid_t, libc::gid_t, libc::gid_t) = (0, 0, 0);
            assert_eq!(unsafe { libc::getresgid(&mut real, &mut effective, &mut saved) }, 0);
            // A single-threaded harness prints the test name on the same line first.
            println!("\nobserved-groups={real},{effective},{saved}");
            return;
        }
        let gid = unsafe { libc::getgid() };
        let mut command = Command::new(std::env::current_exe().unwrap());
        command.args(["--exact", "child_credentials::tests::external_exec_keeps_only_the_real_group", "--nocapture"])
            .env(MARKER, "1");
        prepare(&mut command);
        let result = command.output().unwrap();
        let (stdout, stderr) = (String::from_utf8_lossy(&result.stdout), String::from_utf8_lossy(&result.stderr));
        assert!(result.status.success(), "child failed: {}\n{stdout}\n{stderr}", result.status);
        assert!(stdout.lines().any(|line| line == format!("observed-groups={gid},{gid},{gid}")),
            "child of gid {gid} reported:\n{stdout}\n{stderr}");
    }

    #[test]
    fn drop_groups_normalizes_differing_effective_and_saved_gids_and_fails_closed() {
        let cur = std::cell::Cell::new((1000u32, 2000u32, 2000u32));
        let mut eperm_set = false;
        let rc = drop_groups_with(
            || cur.get().0,
            |r, e, s| {
                cur.set((r, e, s));
                0
            },
            |r, e, s| {
                let (cr, ce, cs) = cur.get();
                *r = cr;
                *e = ce;
                *s = cs;
                0
            },
            || eperm_set = true,
        );
        assert_eq!(rc, 0);
        assert_eq!(cur.get(), (1000, 1000, 1000));
        assert!(!eperm_set);

        // If setresgid leaves a differing effective group, readback refuses with EPERM.
        let mut eperm_set = false;
        let rc = drop_groups_with(
            || 1000,
            |_, _, _| 0,
            |r, e, s| {
                *r = 1000;
                *e = 2000;
                *s = 1000;
                0
            },
            || eperm_set = true,
        );
        assert_eq!(rc, -1);
        assert!(eperm_set);

        // If setresgid leaves a differing saved group, readback refuses with EPERM.
        let mut eperm_set = false;
        let rc = drop_groups_with(
            || 1000,
            |_, _, _| 0,
            |r, e, s| {
                *r = 1000;
                *e = 1000;
                *s = 2000;
                0
            },
            || eperm_set = true,
        );
        assert_eq!(rc, -1);
        assert!(eperm_set);

        // If getresgid itself fails, drop_groups refuses.
        assert_eq!(
            drop_groups_with(|| 1000, |_, _, _| 0, |_, _, _| -1, || {}),
            -1
        );

        // If setresgid itself fails, drop_groups refuses.
        assert_eq!(
            drop_groups_with(|| 1000, |_, _, _| -1, |_, _, _| 0, || {}),
            -1
        );
    }

    #[test]
    fn generic_shell_permission_is_unavailable_on_linux() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("capabilities");
        let read = |name| serde_json::from_slice::<serde_json::Value>(
            &std::fs::read(root.join(name)).unwrap()).unwrap();
        let default = read("default.json");
        assert!(!default["permissions"].as_array().unwrap().iter().any(|entry|
            entry["identifier"] == "shell:allow-open" || entry == "shell:allow-open"));
        let scoped = read("platform-shell-open.json");
        assert_eq!(scoped["platforms"], serde_json::json!(["macOS", "windows"]));
        assert_eq!(scoped["permissions"][0]["identifier"], "shell:allow-open");
    }
}
