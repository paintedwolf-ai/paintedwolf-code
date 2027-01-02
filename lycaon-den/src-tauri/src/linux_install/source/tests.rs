use super::{command::{Output, Reader}, query::observe, *};
use std::collections::VecDeque;

struct Fake {
    outputs: VecDeque<Result<Output, QueryReason>>,
    calls: Vec<(String, Vec<String>)>,
}
impl Fake {
    fn new(outputs: Vec<Result<Output, QueryReason>>) -> Self { Self { outputs: outputs.into(), calls: Vec::new() } }
}
impl Reader for Fake {
    fn read(&mut self, program: &str, args: &[&str]) -> Result<Output, QueryReason> {
        self.calls.push((program.into(), args.iter().map(|a| (*a).into()).collect()));
        self.outputs.pop_front().expect("unexpected package-manager query")
    }
}
fn output(raw: &str) -> Result<Output, QueryReason> { Ok(Output { code: 0, stdout: raw.into() }) }
fn apt_report() -> serde_json::Value {
    serde_json::json!({"schema":1,"adapter_available":true,"installed":"1.0.2~rc.1","architecture":"amd64","held":false,
        "candidate":{"version":"1.0.2","architecture":"amd64","newer":true,"priority":700,
            "origins":[{"id":"Painted Wolf Code","suite":"stable","trusted":true}]}})
}
fn apt_facts(report: serde_json::Value) -> PackageSourceFacts {
    observe(PackageFamily::Deb, "painted-wolf-code", &mut Fake::new(vec![output(&report.to_string())]))
}

#[test]
fn a_generation_does_not_establish_an_owner_pin_or_package_source() {
    let mut fake = Fake::new(vec![]);
    let facts = observe(PackageFamily::Nix, "painted-wolf-code", &mut fake);
    assert_eq!(facts.availability, SourceAvailability::Unknown);
    assert_eq!(facts.reason, Some(QueryReason::UnsupportedOwner));
    assert_eq!(facts.owner, None);
    assert_eq!(facts.pinned, None);
    assert!(!facts.cached_only);
    assert!(fake.calls.is_empty());
}

#[test]
fn initial_database_ownership_does_not_establish_source_policy() {
    for family in [PackageFamily::Deb, PackageFamily::Rpm, PackageFamily::Pacman] {
        let facts = PackageSourceFacts::for_family(family);
        assert_eq!(facts.owner, Some(PackageOwner::SystemPackageManager));
        assert_eq!(facts.availability, SourceAvailability::NotChecked);
        assert_eq!(facts.pinned, None);
        assert_eq!(facts.checked_at, None);
        assert_eq!(facts.candidate, None);
    }
}

#[test]
fn apt_uses_the_native_policy_candidate_and_preserves_package_version_and_suite() {
    let facts = apt_facts(apt_report());
    assert_eq!(facts.availability, SourceAvailability::CandidateFound);
    assert_eq!(facts.database_version.as_deref(), Some("1.0.2~rc.1"));
    assert_eq!(facts.selection_priority, Some(700));
    assert_eq!(facts.held, Some(false));
    assert_eq!(facts.pinned, None);
    assert!(facts.cached_only && facts.checked_at.is_some());
    let candidate = facts.candidate.unwrap();
    assert_eq!(candidate.version, "1.0.2");
    assert_eq!(candidate.repositories[0].suite.as_deref(), Some("stable"));
    assert_eq!(candidate.repositories[0].trusted, Some(true));
}

#[test]
fn absent_apt_origin_names_or_suites_remain_unknown_instead_of_becoming_channels() {
    let mut report = apt_report();
    report["candidate"]["origins"][0]["id"] = "".into();
    report["candidate"]["origins"][0]["suite"] = "".into();
    let facts = apt_facts(report);
    assert_eq!(facts.availability, SourceAvailability::CandidateFound);
    let candidate = facts.candidate.unwrap();
    let repository = &candidate.repositories[0];
    assert_eq!(repository.id, "");
    assert_eq!(repository.suite, None);
}

#[test]
fn fresh_path_ownership_is_separate_from_the_captured_running_package() {
    let path = std::path::Path::new("/opt/painted-wolf-code/bin/painted-wolf-code");
    let mut fake = Fake::new(vec![output("painted-wolf-code: /opt/painted-wolf-code/bin/painted-wolf-code\n"), output(&apt_report().to_string())]);
    let facts = query::observe_installation(PackageFamily::Deb, "painted-wolf-code", Some(path), &mut fake);
    assert_eq!(facts.database_owner.as_deref(), Some("painted-wolf-code"));
    assert_eq!(facts.database_version.as_deref(), Some("1.0.2~rc.1"));
    assert_eq!(facts.availability, SourceAvailability::CandidateFound);
    assert_eq!(fake.calls[0].1[1], path.to_str().unwrap());
    let mut fake = Fake::new(vec![output("replacement-package: /opt/painted-wolf-code/bin/painted-wolf-code\n")]);
    let facts = query::observe_installation(PackageFamily::Deb, "painted-wolf-code", Some(path), &mut fake);
    assert_eq!(facts.database_owner.as_deref(), Some("replacement-package"));
    assert_eq!((facts.availability, facts.reason), (SourceAvailability::Blocked, Some(QueryReason::OwnerChanged)));
    assert!(facts.candidate.is_none() && facts.database_version.is_none());
    assert_eq!(fake.calls.len(), 1, "ownership change must stop candidate queries for the old package");
}

#[test]
fn fresh_rpm_and_pacman_owner_queries_refuse_ambiguity_and_database_failure() {
    let path = std::path::Path::new("/opt/painted-wolf-code/bin/painted-wolf-code");
    for family in [PackageFamily::Rpm, PackageFamily::Pacman] {
        let mut fake = Fake::new(vec![output("other-package\n")]);
        let facts = query::observe_installation(family, "painted-wolf-code", Some(path), &mut fake);
        assert_eq!(facts.reason, Some(QueryReason::OwnerChanged));
        assert_eq!(facts.database_owner.as_deref(), Some("other-package"));
        let mut fake = Fake::new(vec![output("painted-wolf-code\nother-package\n")]);
        assert_eq!(query::observe_installation(family, "painted-wolf-code", Some(path), &mut fake).reason, Some(QueryReason::InvalidResponse));
        let mut fake = Fake::new(vec![Ok(Output { code: 1, stdout: "no package owns this file".into() })]);
        assert_eq!(query::observe_installation(family, "painted-wolf-code", Some(path), &mut fake).reason, Some(QueryReason::QueryFailed));
    }
    let mut fake = Fake::new(vec![]);
    assert_eq!(query::observe_installation(PackageFamily::Deb, "painted-wolf-code", None, &mut fake).reason, Some(QueryReason::InvalidResponse));
    assert!(fake.calls.is_empty());
}

#[test]
fn apt_hold_untrusted_and_missing_cache_are_explicit_outcomes() {
    let mut report = apt_report(); report["held"] = true.into();
    let facts = apt_facts(report);
    assert_eq!((facts.availability, facts.reason), (SourceAvailability::Blocked, Some(QueryReason::Held)));
    assert!(facts.candidate.is_some());
    let mut report = apt_report(); report["candidate"]["origins"][0]["trusted"] = false.into();
    let facts = apt_facts(report);
    assert_eq!((facts.availability, facts.reason), (SourceAvailability::Blocked, Some(QueryReason::UntrustedSource)));
    let mut report = apt_report(); report["candidate"]["origins"] = serde_json::json!([]);
    assert_eq!(apt_facts(report).reason, Some(QueryReason::NoCachedCandidate));
    let mut report = apt_report(); report["candidate"] = serde_json::Value::Null;
    assert_eq!(apt_facts(report).reason, Some(QueryReason::NoCachedCandidate));
}

#[test]
fn apt_current_missing_install_and_wrong_architecture_cannot_become_an_upgrade() {
    let mut report = apt_report(); report["candidate"]["newer"] = false.into();
    assert_eq!(apt_facts(report).availability, SourceAvailability::NoNewerCandidate);
    let report = serde_json::json!({"schema":1,"adapter_available":true,"installed":null,"architecture":null,"held":null,"candidate":null});
    assert_eq!(apt_facts(report).reason, Some(QueryReason::NotInstalled));
    let mut report = apt_report(); report["held"] = serde_json::Value::Null;
    assert_eq!(apt_facts(report).reason, Some(QueryReason::InvalidResponse));
    let mut report = apt_report(); report["candidate"]["architecture"] = "arm64".into();
    let facts = apt_facts(report);
    assert_eq!((facts.availability, facts.reason), (SourceAvailability::Failed, Some(QueryReason::WrongArchitecture)));
    assert_eq!(facts.candidate, None);
    assert_eq!(apt_facts(serde_json::json!({"schema":1,"adapter_available":false})).reason, Some(QueryReason::AdapterUnavailable));
}

#[test]
fn dnf5_candidate_is_not_a_versionlock_or_transaction_policy_claim() {
    let mut fake = Fake::new(vec![output("painted-wolf-code\t1.0.2~rc.1-1\tx86_64\n"), Ok(Output { code: 100,
        stdout: serde_json::json!({"updates":[{"name":"painted-wolf-code","evr":"1.0.2-1","arch":"x86_64","repository":"painted-wolf-code-stable"}]}).to_string() })]);
    let facts = observe(PackageFamily::Rpm, "painted-wolf-code", &mut fake);
    assert_eq!(facts.availability, SourceAvailability::Unknown);
    assert_eq!(facts.reason, Some(QueryReason::PolicyUnobserved));
    assert_eq!(facts.held, None);
    assert_eq!(facts.candidate.unwrap().version, "1.0.2-1");
    assert!(fake.calls[1].1.iter().any(|a| a == "--cacheonly"));
}

#[test]
fn dnf4_fallback_is_only_for_an_absent_dnf5_interface() {
    let mut fake = Fake::new(vec![output("painted-wolf-code\t1.0.2-1\tx86_64\n"), Err(QueryReason::AdapterUnavailable), output("painted-wolf-code\t1.1.0-1\tx86_64\tconfigured-repo\n")]);
    let facts = observe(PackageFamily::Rpm, "painted-wolf-code", &mut fake);
    assert_eq!(facts.candidate.unwrap().repositories[0].id, "configured-repo");
    assert_eq!(fake.calls[2].0, "/usr/bin/dnf");
    for reason in [QueryReason::TimedOut, QueryReason::QueryFailed, QueryReason::InvalidResponse] {
        let mut fake = Fake::new(vec![output("painted-wolf-code\t1.0.2-1\tx86_64\n"), Err(reason)]);
        let facts = observe(PackageFamily::Rpm, "painted-wolf-code", &mut fake);
        assert_eq!(facts.reason, Some(reason));
        assert_eq!(fake.calls.len(), 2);
        assert_eq!(facts.candidate, None);
    }
}

fn pacman_facts(ignore: &str, groups: &str, candidate: &str) -> (PackageSourceFacts, Fake) {
    let mut fake = Fake::new(vec![output("painted-wolf-code 1.0.2pre.rc.1-2\n"), output(ignore), output(groups), output("x86_64\n"), output(candidate)]);
    (observe(PackageFamily::Pacman, "painted-wolf-code", &mut fake), fake)
}

#[test]
fn pacman_uses_print_only_full_upgrade_selection_without_refresh_or_partial_upgrade() {
    let (facts, fake) = pacman_facts("", "", "dependency\t3.0-1\tx86_64\tcore\npainted-wolf-code\t1.0.2-2\tx86_64\tconfigured-source\n");
    assert_eq!(facts.availability, SourceAvailability::CandidateFound);
    assert_eq!(facts.held, Some(false));
    assert_eq!(facts.database_version.as_deref(), Some("1.0.2pre.rc.1-2"));
    assert_eq!(facts.candidate.unwrap().version, "1.0.2-2");
    let upgrade = fake.calls.last().unwrap();
    assert_eq!(upgrade.0, "/usr/bin/pacman");
    assert!(upgrade.1.iter().any(|a| a == "--print"));
    assert!(!upgrade.1.iter().any(|a| a.contains('y') || a == "painted-wolf-code"));
}

#[test]
fn pacman_holds_globs_groups_and_missing_candidates_remain_distinct() {
    let (facts, _) = pacman_facts("painted-*\n", "", "");
    assert_eq!((facts.availability, facts.reason), (SourceAvailability::Blocked, Some(QueryReason::Held)));
    let (facts, _) = pacman_facts("unrelated\n", "desktop\n", "");
    assert_eq!(facts.held, None);
    assert_eq!(facts.reason, Some(QueryReason::PolicyUnobserved));
    let (facts, _) = pacman_facts("", "", "");
    assert_eq!(facts.reason, Some(QueryReason::NoCachedCandidate));
    assert_eq!(facts.candidate, None);
    let (facts, _) = pacman_facts("", "", "painted-wolf-code\t1.1-1\taarch64\tcore\n");
    assert_eq!(facts.reason, Some(QueryReason::WrongArchitecture));
}

#[test]
fn failed_fresh_query_does_not_retain_an_old_positive_candidate() {
    for reason in [QueryReason::TimedOut, QueryReason::OutputLimit, QueryReason::Cancelled, QueryReason::QueryFailed] {
        let mut fake = Fake::new(vec![Err(reason)]);
        let facts = observe(PackageFamily::Deb, "painted-wolf-code", &mut fake);
        assert_eq!(facts.availability, SourceAvailability::Failed);
        assert_eq!(facts.reason, Some(reason));
        assert!(facts.candidate.is_none() && facts.database_version.is_none());
    }
    let mut fake = Fake::new(vec![]);
    assert_eq!(observe(PackageFamily::Rpm, "--option", &mut fake).reason, Some(QueryReason::InvalidResponse));
    assert!(fake.calls.is_empty());
}

#[test]
fn generic_package_database_exit_codes_do_not_claim_that_a_package_is_absent() {
    for family in [PackageFamily::Rpm, PackageFamily::Pacman] {
        let mut fake = Fake::new(vec![Ok(Output { code: 1, stdout: "not installed, held or database failed".into() })]);
        let facts = observe(family, "painted-wolf-code", &mut fake);
        assert_eq!(facts.reason, Some(QueryReason::QueryFailed));
        assert_eq!(facts.database_version, None);
    }
}

#[cfg(target_os = "linux")]
#[test]
fn os_query_is_bounded_and_ignores_error_prose() {
    use std::{sync::{Arc, atomic::{AtomicBool, Ordering}}, time::Duration};
    // Letting the query finish would yield an output, so TimedOut proves the deadline ended it.
    let mut reader = command::OsReader::new(Duration::from_millis(60), Arc::new(AtomicBool::new(false)));
    assert!(matches!(reader.read("/bin/sh", &["-c", "sleep 20 & wait"]), Err(QueryReason::TimedOut)));
    let mut reader = command::OsReader::new(crate::test_support::NO_DEADLINE, Arc::new(AtomicBool::new(false)));
    let result = reader.read("/bin/sh", &["-c", "printf held; printf 'not installed' >&2; exit 7"]).unwrap();
    assert_eq!(result.code, 7);
    assert_eq!(result.stdout, "held");
    let result = reader.read("/bin/sh", &["-c", "yes x"]).err();
    assert_eq!(result, Some(QueryReason::OutputLimit));
    // Cancellation arrives once the query is running.
    let scratch = crate::test_support::TempDir::new("os-query-cancel");
    let running = scratch.join("running");
    let script = format!(": > '{}'; sleep 1000000 & wait", running.display());
    let cancelled = Arc::new(AtomicBool::new(false));
    let signal = cancelled.clone();
    let cancel = std::thread::spawn(move || {
        while !running.exists() {
            std::thread::sleep(Duration::from_millis(1));
        }
        signal.store(true, Ordering::Release);
    });
    let mut reader = command::OsReader::new(crate::test_support::NO_DEADLINE, cancelled);
    assert!(matches!(reader.read("/bin/sh", &["-c", script.as_str()]), Err(QueryReason::Cancelled)));
    cancel.join().unwrap();
}

#[test]
fn failed_check_after_good_check_clears_previous_package_candidate_and_shows_reason() {
    let path = std::path::Path::new("/opt/painted-wolf-code/bin/painted-wolf-code");
    let mut package = crate::linux_install::InstalledPackage {
        family: PackageFamily::Deb,
        name: "painted-wolf-code".into(),
        version: "1.0.2~rc.1".into(),
        update_command: PackageFamily::Deb.update_command("painted-wolf-code"),
        source: PackageSourceFacts::for_family(PackageFamily::Deb),
    };
    let mut good_reader = Fake::new(vec![
        output("painted-wolf-code: /opt/painted-wolf-code/bin/painted-wolf-code\n"),
        output(&apt_report().to_string()),
    ]);
    package.source = query::observe_installation(package.family, &package.name, Some(path), &mut good_reader);
    assert_eq!(package.source.availability, SourceAvailability::CandidateFound);
    assert_eq!(package.source.candidate.as_ref().map(|c| c.version.as_str()), Some("1.0.2"));
    assert_eq!(package.source.reason, None);

    for reason in [QueryReason::TimedOut, QueryReason::OutputLimit, QueryReason::Cancelled, QueryReason::QueryFailed] {
        let mut failing_reader = Fake::new(vec![Err(reason)]);
        package.source = query::observe_installation(package.family, &package.name, Some(path), &mut failing_reader);
        assert_eq!(package.source.availability, SourceAvailability::Failed);
        assert_eq!(package.source.candidate, None, "stale package candidate must not survive a failed check");
        assert_eq!(package.source.database_version, None);
        assert_eq!(package.source.reason, Some(reason));
    }
}

#[cfg(target_os = "linux")]
#[test]
fn brokered_os_query_bounds_time_output_and_cancellation_and_ends_process() {
    use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
    use std::os::unix::process::{CommandExt, ExitStatusExt};
    use std::process::{Command, Stdio};
    use std::sync::{Arc, atomic::{AtomicBool, AtomicUsize, Ordering}};
    use std::time::Duration;

    let (client, server) = crate::external_launch::brokered::pair().unwrap();
    let killed_on_abandon = Arc::new(AtomicUsize::new(0));
    let killed_ref = killed_on_abandon.clone();

    // Stand-in broker mirroring launchguard's supervisor: spawns each request in its own
    // session/process group and SIGKILLs -pid when the caller closes the call channel.
    let broker_thread = std::thread::spawn(move || {
        let mut payload = vec![0u8; 8192];
        let mut control = vec![0u8; 256];
        loop {
            let mut iov = libc::iovec { iov_base: payload.as_mut_ptr().cast(), iov_len: payload.len() };
            let mut message: libc::msghdr = unsafe { std::mem::zeroed() };
            message.msg_iov = &mut iov;
            message.msg_iovlen = 1;
            message.msg_control = control.as_mut_ptr().cast();
            message.msg_controllen = control.len() as _;
            let read = unsafe { libc::recvmsg(server.as_raw_fd(), &mut message, libc::MSG_CMSG_CLOEXEC) };
            if read <= 0 {
                break;
            }
            let header = unsafe { libc::CMSG_FIRSTHDR(&message) };
            let count = (unsafe { (*header).cmsg_len as usize } - unsafe { libc::CMSG_LEN(0) as usize }) / 4;
            let mut received = vec![0i32; count];
            unsafe {
                std::ptr::copy_nonoverlapping(libc::CMSG_DATA(header).cast::<i32>(), received.as_mut_ptr(), count);
            }
            let channel = unsafe { OwnedFd::from_raw_fd(received[0]) };
            let stdin_fd = unsafe { OwnedFd::from_raw_fd(received[1]) };
            let stdout_fd = unsafe { OwnedFd::from_raw_fd(received[2]) };
            let stderr_fd = unsafe { OwnedFd::from_raw_fd(received[3]) };
            let req: serde_json::Value = serde_json::from_slice(&payload[..read as usize]).unwrap();
            let argv: Vec<String> = req["argv"].as_array().unwrap().iter().map(|v| v.as_str().unwrap().into()).collect();
            let mut cmd = Command::new(&argv[0]);
            cmd.args(&argv[1..])
                .stdin(Stdio::from(stdin_fd))
                .stdout(Stdio::from(stdout_fd))
                .stderr(Stdio::from(stderr_fd));
            unsafe {
                cmd.pre_exec(|| {
                    if libc::setsid() < 0 {
                        return Err(std::io::Error::last_os_error());
                    }
                    Ok(())
                });
            }
            let mut child = cmd.spawn().unwrap();
            drop(cmd);
            let pid = child.id() as i32;
            let started = format!(r#"{{"started":{pid}}}"#);
            unsafe { libc::send(channel.as_raw_fd(), started.as_ptr().cast(), started.len(), libc::MSG_NOSIGNAL); }
            let killed = killed_ref.clone();
            let abandoned = Arc::new(AtomicBool::new(false));
            let abandoned_watch = abandoned.clone();
            let watch_fd = unsafe { libc::dup(channel.as_raw_fd()) };
            let watcher = std::thread::spawn(move || {
                let mut b = [0u8; 1];
                let _ = unsafe { libc::read(watch_fd, b.as_mut_ptr().cast(), 1) };
                unsafe { libc::close(watch_fd); }
                if !abandoned_watch.swap(true, Ordering::AcqRel) {
                    unsafe { libc::kill(-pid, libc::SIGKILL); }
                    killed.fetch_add(1, Ordering::AcqRel);
                }
            });
            let status = child.wait().unwrap();
            if !abandoned.swap(true, Ordering::AcqRel) {
                let exited = match status.signal() {
                    Some(sig) => format!(r#"{{"exited":true,"signal":{sig}}}"#),
                    None => format!(r#"{{"exited":true,"code":{}}}"#, status.code().unwrap_or(-1)),
                };
                unsafe { libc::send(channel.as_raw_fd(), exited.as_ptr().cast(), exited.len(), libc::MSG_NOSIGNAL); }
            }
            drop(channel);
            watcher.join().unwrap();
        }
    });

    // 1. Timeout bounds a hanging brokered command and ends its process group.
    let mut reader = command::OsReader::with_broker(Duration::from_millis(80), Arc::new(AtomicBool::new(false)), client.as_raw_fd());
    assert_eq!(reader.read("/bin/sh", &["-c", "sleep 20 & wait"]).err(), Some(QueryReason::TimedOut));

    // 2. Output limit stops a runaway stream while running and ends its process group.
    let mut reader = command::OsReader::with_broker(Duration::from_secs(10), Arc::new(AtomicBool::new(false)), client.as_raw_fd());
    assert_eq!(reader.read("/bin/sh", &["-c", "yes x"]).err(), Some(QueryReason::OutputLimit));

    // 3. Cancellation stops a running brokered command and ends its process group.
    let scratch = crate::test_support::TempDir::new("broker-query-cancel");
    let running = scratch.join("running");
    let script = format!(": > '{}'; sleep 20 & wait", running.display());
    let cancelled = Arc::new(AtomicBool::new(false));
    let signal = cancelled.clone();
    let cancel = std::thread::spawn(move || {
        while !running.exists() {
            std::thread::sleep(Duration::from_millis(1));
        }
        signal.store(true, Ordering::Release);
    });
    let mut reader = command::OsReader::with_broker(Duration::from_secs(10), cancelled, client.as_raw_fd());
    assert_eq!(reader.read("/bin/sh", &["-c", script.as_str()]).err(), Some(QueryReason::Cancelled));
    cancel.join().unwrap();

    // 4. Normal bounded brokered command preserves exit status and stdout, ignoring stderr prose.
    let mut reader = command::OsReader::with_broker(Duration::from_secs(10), Arc::new(AtomicBool::new(false)), client.as_raw_fd());
    let result = reader.read("/bin/sh", &["-c", "printf held; printf 'not installed' >&2; exit 7"]).unwrap();
    assert_eq!(result.code, 7);
    assert_eq!(result.stdout, "held");

    drop(client);
    broker_thread.join().unwrap();
    assert_eq!(killed_on_abandon.load(Ordering::Acquire), 3, "timeout, output limit, and cancellation must all end the brokered process");
}

#[cfg(target_os = "linux")]
#[test]
fn brokered_missing_program_returns_adapter_unavailable_and_falls_through_to_rpm() {
    use std::os::fd::AsRawFd;
    use std::sync::{Arc, atomic::AtomicBool};

    let (client, server) = crate::external_launch::brokered::pair().unwrap();
    let broker_thread = std::thread::spawn(move || {
        let mut payload = vec![0u8; 8192];
        let mut control = vec![0u8; 256];
        loop {
            let mut iov = libc::iovec { iov_base: payload.as_mut_ptr().cast(), iov_len: payload.len() };
            let mut message: libc::msghdr = unsafe { std::mem::zeroed() };
            message.msg_iov = &mut iov;
            message.msg_iovlen = 1;
            message.msg_control = control.as_mut_ptr().cast();
            message.msg_controllen = control.len() as _;
            let read = unsafe { libc::recvmsg(server.as_raw_fd(), &mut message, libc::MSG_CMSG_CLOEXEC) };
            if read <= 0 {
                break;
            }
            let header = unsafe { libc::CMSG_FIRSTHDR(&message) };
            let count = (unsafe { (*header).cmsg_len as usize } - unsafe { libc::CMSG_LEN(0) as usize }) / 4;
            let mut received = vec![0i32; count];
            unsafe {
                std::ptr::copy_nonoverlapping(libc::CMSG_DATA(header).cast::<i32>(), received.as_mut_ptr(), count);
            }
            let req: serde_json::Value = serde_json::from_slice(&payload[..read as usize]).unwrap();
            let program = req["argv"][0].as_str().unwrap();
            match program {
                "/usr/bin/dpkg-query" => {
                    let msg = br#"{"error":"absent binary","error_code":"not_found"}"#;
                    unsafe { libc::send(received[0], msg.as_ptr().cast(), msg.len(), libc::MSG_NOSIGNAL); }
                }
                "/usr/bin/prose-only" => {
                    let msg = br#"{"error":"no such file or directory"}"#;
                    unsafe { libc::send(received[0], msg.as_ptr().cast(), msg.len(), libc::MSG_NOSIGNAL); }
                }
                "/usr/bin/rpm" => {
                    let out = b"painted-wolf-code\t1.2.3\n";
                    unsafe { libc::write(received[2], out.as_ptr().cast(), out.len()); }
                    for json in [br#"{"started":99}"#.as_slice(), br#"{"exited":true,"code":0}"#.as_slice()] {
                        unsafe { libc::send(received[0], json.as_ptr().cast(), json.len(), libc::MSG_NOSIGNAL); }
                    }
                }
                other => panic!("unexpected brokered program {other}"),
            }
            for fd in received {
                unsafe { libc::close(fd); }
            }
        }
    });

    let mut reader = command::OsReader::with_broker(crate::test_support::NO_DEADLINE, Arc::new(AtomicBool::new(false)), client.as_raw_fd());
    // Prose saying "no such file or directory" without typed error_code stays QueryFailed.
    assert_eq!(reader.read("/usr/bin/prose-only", &[]).err(), Some(QueryReason::QueryFailed));
    // Typed not_found for dpkg-query maps to AdapterUnavailable so owner() continues to RPM.
    let found = crate::linux_install::owner(std::path::Path::new("/opt/painted-wolf-code/bin/painted-wolf-code"), &mut reader)
        .expect("missing dpkg-query must fall through to rpm")
        .expect("rpm must report the owning package");
    assert_eq!((found.family, found.name.as_str(), found.version.as_str()), (PackageFamily::Rpm, "painted-wolf-code", "1.2.3"));

    drop(client);
    broker_thread.join().unwrap();
}
