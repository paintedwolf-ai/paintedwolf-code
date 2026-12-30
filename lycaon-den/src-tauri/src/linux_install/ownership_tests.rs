//! Ownership that the package database did not establish stays unknown and is asked again.
use super::*;
use source::{Output, Reader};
use std::collections::VecDeque;

const EXE: &str = "/opt/painted-wolf-code/bin/painted-wolf-code";

struct Scripted(VecDeque<(&'static str, Vec<&'static str>, Result<Output, QueryReason>)>);
impl Reader for Scripted {
    fn read(&mut self, program: &str, args: &[&str]) -> Result<Output, QueryReason> {
        let (want_program, want_args, result) = self.0.pop_front().expect("unexpected package-manager query");
        assert_eq!(program, want_program, "unexpected package-manager program");
        assert_eq!(args, want_args.as_slice(), "unexpected args for {program}");
        result
    }
}
impl Drop for Scripted {
    fn drop(&mut self) {
        if !std::thread::panicking() {
            assert!(
                self.0.is_empty(),
                "unconsumed scripted package-manager replies remaining: {}",
                self.0.len()
            );
        }
    }
}

fn scripted(outputs: Vec<(&'static str, Vec<&'static str>, Result<Output, QueryReason>)>) -> Scripted { Scripted(outputs.into()) }
fn exit(code: i32, stdout: &str) -> Result<Output, QueryReason> { Ok(Output { code, stdout: stdout.into() }) }
fn fresh_cache() -> &'static OnceLock<Option<InstalledPackage>> { Box::leak(Box::new(OnceLock::new())) }

const DPKG: &str = "/usr/bin/dpkg-query";
const RPM: &str = "/usr/bin/rpm";
const PACMAN: &str = "/usr/bin/pacman";
fn dpkg_s() -> Vec<&'static str> { vec!["-S", EXE] }
fn dpkg_w(pkg: &'static str) -> Vec<&'static str> { vec!["-W", "-f=${Version}", pkg] }
fn rpm_qf() -> Vec<&'static str> { vec!["-qf", "--qf", "%{NAME}\t%{VERSION}\n", EXE] }
fn pacman_qoq() -> Vec<&'static str> { vec!["-Qoq", "--", EXE] }

#[test]
fn every_manager_reporting_no_owner_is_unpackaged() {
    let mut reader = scripted(vec![
        (DPKG, dpkg_s(), exit(1, "")),
        (RPM, rpm_qf(), Err(QueryReason::AdapterUnavailable)),
        (PACMAN, pacman_qoq(), exit(1, "")),
    ]);
    assert_eq!(owner(Path::new(EXE), &mut reader), Ok(None));
}

#[test]
fn an_unanswered_or_unreadable_database_is_never_unpackaged() {
    for (outputs, reason) in [
        (vec![(DPKG, dpkg_s(), Err(QueryReason::TimedOut))], QueryReason::TimedOut),
        (vec![(DPKG, dpkg_s(), Err(QueryReason::OutputLimit))], QueryReason::OutputLimit),
        (vec![(DPKG, dpkg_s(), Err(QueryReason::QueryFailed))], QueryReason::QueryFailed),
        (vec![(DPKG, dpkg_s(), exit(2, ""))], QueryReason::QueryFailed),
        (vec![(DPKG, dpkg_s(), exit(1, "")), (RPM, rpm_qf(), exit(0, "painted-wolf-code\t1.0.2\nother\t1.0\n"))], QueryReason::InvalidResponse),
        (vec![(DPKG, dpkg_s(), exit(1, "")), (RPM, rpm_qf(), Err(QueryReason::AdapterUnavailable)), (PACMAN, pacman_qoq(), Err(QueryReason::TimedOut))], QueryReason::TimedOut),
        (vec![(DPKG, dpkg_s(), exit(0, &format!("painted-wolf-code:amd64, other: {EXE}\n")))], QueryReason::InvalidResponse),
        (vec![(DPKG, dpkg_s(), exit(0, &format!("painted-wolf-code: {EXE}\n"))), (DPKG, dpkg_w("painted-wolf-code"), Err(QueryReason::TimedOut))], QueryReason::TimedOut),
        (vec![(DPKG, dpkg_s(), exit(0, &format!("painted-wolf-code: {EXE}\n"))), (DPKG, dpkg_w("painted-wolf-code"), exit(1, ""))], QueryReason::QueryFailed),
    ] {
        assert_eq!(owner(Path::new(EXE), &mut scripted(outputs)), Err(reason));
    }
}

#[test]
fn unknown_ownership_is_not_cached_and_the_next_request_queries_again() {
    let cache = fresh_cache();
    let timed_out = resolve(cache, || owner(Path::new(EXE), &mut scripted(vec![(DPKG, dpkg_s(), Err(QueryReason::TimedOut))])));
    assert_eq!(timed_out, Ownership::Unknown(QueryReason::TimedOut));
    assert_eq!(timed_out.package(), None);
    let found = resolve(cache, || {
        owner(Path::new(EXE), &mut scripted(vec![
            (DPKG, dpkg_s(), exit(0, &format!("painted-wolf-code: {EXE}\n"))),
            (DPKG, dpkg_w("painted-wolf-code"), exit(0, "1.0.2")),
        ]))
    });
    let package = found.package().expect("the retry establishes the owner");
    assert_eq!((package.family, package.name.as_str(), package.version.as_str()), (PackageFamily::Deb, "painted-wolf-code", "1.0.2"));
    assert_eq!(resolve(cache, || panic!("a definitive owner is not queried again")), found);
}

#[test]
fn a_definitive_unpackaged_answer_is_kept() {
    let cache = fresh_cache();
    assert_eq!(resolve(cache, || Ok(None)), Ownership::Unpackaged);
    assert_eq!(resolve(cache, || panic!("a definitive answer is not queried again")), Ownership::Unpackaged);
}

/// Runs stand-in package-manager executables through the bounded OS reader.
#[cfg(target_os = "linux")]
struct StandIns { dir: crate::test_support::TempDir, deadline: std::time::Duration }

#[cfg(target_os = "linux")]
impl Reader for StandIns {
    fn read(&mut self, program: &str, args: &[&str]) -> Result<Output, QueryReason> {
        let name = Path::new(program).file_name().unwrap();
        let stand_in = self.dir.join(name);
        if !stand_in.exists() { return Err(QueryReason::AdapterUnavailable); }
        source::PerQuery(self.deadline).read(stand_in.to_str().unwrap(), args)
    }
}

#[cfg(target_os = "linux")]
#[test]
fn a_package_manager_that_misses_the_deadline_is_unknown_until_it_answers() {
    use std::os::unix::fs::PermissionsExt;
    let dir = crate::test_support::TempDir::new("ownership-deadline");
    let dpkg = dir.join("dpkg-query");
    // Queries outlive the deadline while the marker exists; otherwise they answer like dpkg-query.
    let stalled = dir.join("dpkg-query.stalled");
    std::fs::write(&stalled, "").unwrap();
    std::fs::write(&dpkg, "#!/bin/sh\nif [ -e \"$0.stalled\" ]; then exec sleep 30; fi\ncase \"$1\" in\n  -S) printf 'painted-wolf-code: %s\\n' \"$2\" ;;\n  -W) printf '1.0.2' ;;\nesac\n").unwrap();
    std::fs::set_permissions(&dpkg, std::fs::Permissions::from_mode(0o755)).unwrap();
    let mut stand_ins = StandIns { dir, deadline: std::time::Duration::from_millis(300) };
    let cache = fresh_cache();
    assert_eq!(resolve(cache, || owner(Path::new(EXE), &mut stand_ins)), Ownership::Unknown(QueryReason::TimedOut));
    std::fs::remove_file(&stalled).unwrap();
    stand_ins.deadline = crate::test_support::NO_DEADLINE;
    let package = resolve(cache, || owner(Path::new(EXE), &mut stand_ins)).package().expect("the retry establishes the owner");
    assert_eq!((package.name.as_str(), package.version.as_str()), ("painted-wolf-code", "1.0.2"));
}
