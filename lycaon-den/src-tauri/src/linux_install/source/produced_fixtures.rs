//! The source facts Den's package notice tests consume are the facts these adapters produce.
use super::{command::{Output, Reader}, query::observe, *};
use std::collections::VecDeque;

/// Expected command, arguments, exit status, and standard output of each package-manager query, in order.
struct Replies(VecDeque<(&'static str, Vec<&'static str>, i32, &'static str)>);
impl Reader for Replies {
    fn read(&mut self, program: &str, args: &[&str]) -> Result<Output, QueryReason> {
        let (want_program, want_args, code, stdout) = self.0.pop_front().expect("unexpected package-manager query");
        assert_eq!(program, want_program, "unexpected package-manager program");
        if want_args.as_slice() != ["*"] {
            assert_eq!(args, want_args.as_slice(), "unexpected args for {program}");
        }
        Ok(Output { code, stdout: stdout.into() })
    }
}

fn produced(family: PackageFamily, replies: Vec<(&'static str, Vec<&'static str>, i32, &'static str)>) -> serde_json::Value {
    let mut reader = Replies(replies.into());
    let mut facts = observe(family, "painted-wolf-code", &mut reader);
    assert!(reader.0.is_empty(), "unconsumed package-manager replies remaining: {}", reader.0.len());
    assert!(facts.checked_at.is_some());
    facts.checked_at = None;
    serde_json::to_value(facts).unwrap()
}

fn fixture(raw: &str) -> serde_json::Value { serde_json::from_str(raw).unwrap() }

const APT_CANDIDATE: &str = r#"{"schema":1,"adapter_available":true,"installed":"1.0.2~rc.1","architecture":"amd64","held":false,
    "candidate":{"version":"1.0.2","architecture":"amd64","newer":true,"priority":700,
    "origins":[{"id":"Painted Wolf Code","suite":"stable","trusted":true}]}}"#;
const APT_HELD: &str = r#"{"schema":1,"adapter_available":true,"installed":"1.0.2~rc.1","architecture":"amd64","held":true,
    "candidate":{"version":"1.0.2","architecture":"amd64","newer":true,"priority":700,
    "origins":[{"id":"Painted Wolf Code","suite":"stable","trusted":true}]}}"#;
const PACMAN_INSTALLED: &str = "painted-wolf-code 1.0.2pre.rc.1-2\n";

#[test]
fn apt_policy_candidates_and_holds_match_the_den_fixtures() {
    assert_eq!(produced(PackageFamily::Deb, vec![("/usr/bin/python3", vec!["*"], 0, APT_CANDIDATE)]),
        fixture(include_str!("../../../../src/settings/system/fixtures/package-source-apt-candidate.json")));
    assert_eq!(produced(PackageFamily::Deb, vec![("/usr/bin/python3", vec!["*"], 0, APT_HELD)]),
        fixture(include_str!("../../../../src/settings/system/fixtures/package-source-apt-held.json")));
}

#[test]
fn pacman_selection_and_ignore_rules_match_the_den_fixtures() {
    let upgrade: &'static str = "painted-wolf-code\t1.0.2-2\tx86_64\tconfigured-source\n";
    let print_args = vec!["-Su", "--print", "--print-format", "%n\t%v\t%a\t%r"];
    assert_eq!(produced(PackageFamily::Pacman, vec![
        ("/usr/bin/pacman", vec!["-Q", "--", "painted-wolf-code"], 0, PACMAN_INSTALLED),
        ("/usr/bin/pacman-conf", vec!["IgnorePkg"], 0, ""),
        ("/usr/bin/pacman-conf", vec!["IgnoreGroup"], 0, ""),
        ("/usr/bin/pacman-conf", vec!["Architecture"], 0, "x86_64\n"),
        ("/usr/bin/pacman", print_args.clone(), 0, upgrade),
    ]),
        fixture(include_str!("../../../../src/settings/system/fixtures/package-source-pacman-candidate.json")));
    assert_eq!(produced(PackageFamily::Pacman, vec![
        ("/usr/bin/pacman", vec!["-Q", "--", "painted-wolf-code"], 0, PACMAN_INSTALLED),
        ("/usr/bin/pacman-conf", vec!["IgnorePkg"], 0, "painted-*\n"),
        ("/usr/bin/pacman-conf", vec!["IgnoreGroup"], 0, ""),
        ("/usr/bin/pacman-conf", vec!["Architecture"], 0, "x86_64\n"),
        ("/usr/bin/pacman", print_args, 0, ""),
    ]),
        fixture(include_str!("../../../../src/settings/system/fixtures/package-source-pacman-ignored.json")));
}

#[test]
fn dnf_candidates_without_versionlock_policy_match_the_den_fixture() {
    let updates: &'static str = r#"{"updates":[{"name":"painted-wolf-code","evr":"1.0.2-1","arch":"x86_64","repository":"painted-wolf-code-stable"}]}"#;
    assert_eq!(produced(PackageFamily::Rpm, vec![
        ("/usr/bin/rpm", vec!["-q", "--qf", "%{NAME}\t%{EVR}\t%{ARCH}\n", "--", "painted-wolf-code"], 0, "painted-wolf-code\t1.0.2~rc.1-1\tx86_64\n"),
        ("/usr/bin/dnf5", vec!["--cacheonly", "--quiet", "check-upgrade", "--json", "painted-wolf-code"], 100, updates),
    ]),
        fixture(include_str!("../../../../src/settings/system/fixtures/package-source-dnf-candidate.json")));
}
