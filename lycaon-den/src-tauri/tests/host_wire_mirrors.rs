//! Rust host-wire mirrors match fixtures generated from Go host types.
//! Source discovery requires each mirror to declare its fixture binding.

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
#[path = "host_wire_mirrors/catalog.rs"]
mod catalog;
#[path = "host_wire_mirrors/local.rs"]
mod local;
#[path = "host_wire_mirrors/source.rs"]
mod source;

use source::{manifest_dir, parse_items, production_source, rust_sources, Item, Kind, Source};

use serde_json::Value;

const FIXTURES: &str = "tests/host_wire_fixtures.json";
const GO_FIXTURE_TEST: &str = "lycaon/test/contract/wire/rust_host_wire_fixtures_contract_test.go";

enum Binding {
    /// Reads one host JSON object.
    Mirror {
        fixture: &'static str,
        /// Host keys the shell ignores, each with its reason.
        ignored: &'static [(&'static str, &'static str)],
        forward: Option<Forward>,
    },
    /// Enum whose variants are exactly a host vocabulary.
    Vocabulary { vocabulary: &'static str },
    /// Enum whose variants cover every value the host wrote for a field.
    ObservedValues { fixture: &'static str, field: &'static str },
    /// Deserialize type that never carries engine output.
    NotHostWire { reason: &'static str },
}

/// A mirror whose fields are re-serialized to the frontend by another type.
struct Forward {
    rust_type: &'static str,
    /// Host key to frontend key, where the shell renames a field.
    renames: &'static [(&'static str, &'static str)],
    /// TypeScript object type that reads the forwarded shape.
    ts_file: &'static str,
    ts_type: &'static str,
}

struct Entry {
    file: &'static str,
    rust_type: &'static str,
    binding: Binding,
}

fn load_fixtures() -> Value {
    let path = manifest_dir().join(FIXTURES);
    let raw = fs::read_to_string(&path).unwrap_or_else(|e| {
        panic!(
            "read {}: {e}\nFix: generate it from the Go host types with \
             UPDATE_RUST_HOST_WIRE_FIXTURES=1 ./task test:contract -- ./test/contract/wire/...",
            path.display()
        )
    });
    serde_json::from_str(&raw).unwrap_or_else(|e| panic!("parse {FIXTURES}: {e}"))
}

fn fixture_examples<'a>(fixtures: &'a Value, fixture: &str) -> (&'a str, Vec<&'a Value>) {
    let entry = &fixtures["fixtures"][fixture];
    let source = entry["source"].as_str().unwrap_or_else(|| {
        panic!("{FIXTURES} has no fixture {fixture:?}; add its Go type to {GO_FIXTURE_TEST} and refresh")
    });
    let examples = entry["examples"].as_array().expect("fixture examples");
    (source, examples.iter().collect())
}

fn object_keys(examples: &[&Value]) -> BTreeSet<String> {
    examples
        .iter()
        .filter_map(|example| example.as_object())
        .flat_map(|object| object.keys().cloned())
        .collect()
}

/// Closest host key, so a misnamed field names its intended key.
fn nearest<'a>(name: &str, keys: &'a BTreeSet<String>) -> Option<&'a String> {
    keys.iter()
        .filter(|key| key.starts_with(name) || name.starts_with(key.as_str()))
        .min_by_key(|key| key.len().abs_diff(name.len()))
}

fn inner_type(ty: &str) -> &str {
    let mut ty = ty.trim();
    for wrapper in ["Option<", "Vec<", "Box<"] {
        if let Some(rest) = ty.strip_prefix(wrapper) {
            ty = rest.strip_suffix('>').unwrap_or(rest);
            return inner_type(ty);
        }
    }
    ty
}

struct MirrorCheck<'a> {
    file: &'a str,
    source: &'a Source,
    go_type: &'a str,
    violations: &'a mut Vec<String>,
}

impl MirrorCheck<'_> {
    /// Compares one Rust struct with the host examples, recursing into nested
    /// structs the same file declares.
    fn compare(&mut self, item: &Item, path: &str, examples: &[&Value], ignored: &[(&str, &str)]) {
        let host = object_keys(examples);
        let rust = item.wire_names(true);
        let ignored_here: BTreeMap<&str, &str> = ignored
            .iter()
            .filter_map(|(key, reason)| {
                let local = key.strip_prefix(path)?;
                (!local.contains('.')).then_some((local, *reason))
            })
            .collect();
        for (name, field) in &rust {
            if !host.contains(name) {
                let hint = nearest(name, &host)
                    .map(|key| format!(" Did you mean `{key}`?"))
                    .unwrap_or_default();
                self.violations.push(format!(
                    "{file}: {rust_type} reads `{path}{name}`, but the host type {go} never sends that key \
                     (host keys: {host:?}).{hint} serde leaves the field empty, so the host's value is silently lost.\n    \
                     Fix: name the Rust field after the host's JSON key (or add #[serde(rename = \"<host key>\")]).",
                    file = self.file,
                    rust_type = item.name,
                    go = self.go_type,
                ));
                continue;
            }
            let nested_ty = inner_type(&field.ty);
            if let Some(nested) = self.source.item(nested_ty).filter(|i| i.kind == Kind::Struct) {
                let nested_examples: Vec<&Value> = examples
                    .iter()
                    .filter_map(|example| example.get(name))
                    .flat_map(|value| match value {
                        Value::Array(values) => values.iter().collect(),
                        other => vec![other],
                    })
                    .collect();
                let nested = nested.clone();
                self.compare(&nested, &format!("{path}{name}."), &nested_examples, ignored);
            }
        }
        for key in &host {
            if rust.contains_key(key) {
                if ignored_here.contains_key(key.as_str()) {
                    self.violations.push(format!(
                        "{}: {} lists `{path}{key}` as ignored but reads it.\n    \
                         Fix: remove it from `ignored` in tests/host_wire_mirrors/.",
                        self.file, item.name
                    ));
                }
                continue;
            }
            if !ignored_here.contains_key(key.as_str()) {
                self.violations.push(format!(
                    "{}: the host type {} sends `{path}{key}`, which {} neither reads nor lists as ignored, \
                     so the shell drops it before the frontend sees it.\n    \
                     Fix: add the field to {} (and forward it), or list it under `ignored` in \
                     tests/host_wire_mirrors.rs with the reason the shell may drop it.",
                    self.file, self.go_type, item.name, item.name
                ));
            }
        }
        for key in ignored_here.keys() {
            if !host.contains(*key) {
                self.violations.push(format!(
                    "{}: {} ignores `{path}{key}`, which the host type {} no longer sends.\n    \
                     Fix: remove the stale entry from `ignored` in tests/host_wire_mirrors/.",
                    self.file, item.name, self.go_type
                ));
            }
        }
    }
}

fn check_forward(file: &str, source: &Source, mirror: &Item, forward: &Forward, violations: &mut Vec<String>) {
    let Some(target) = source.item(forward.rust_type) else {
        violations.push(format!(
            "{file}: forward target {} not found.\n    Fix: update the entry for {} in tests/host_wire_mirrors/.",
            forward.rust_type, mirror.name
        ));
        return;
    };
    let sent = target.wire_names(false);
    for host_key in mirror.wire_names(true).keys() {
        let frontend_key = forward
            .renames
            .iter()
            .find(|(from, _)| from == host_key)
            .map_or(host_key.as_str(), |(_, to)| *to);
        if !sent.contains_key(frontend_key) {
            violations.push(format!(
                "{file}: {} reads host key `{host_key}`, but {} never serializes `{frontend_key}` to the frontend.\n    \
                 Fix: carry the field through {} under the same key.",
                mirror.name, forward.rust_type, forward.rust_type
            ));
        }
    }
    if mirror.name != forward.rust_type {
        let raw = production_source(&manifest_dir().join(file))
            .unwrap_or_else(|| panic!("read production source for {file}"));
        let forwarded_fields: Vec<(String, String)> = mirror
            .wire_names(true)
            .keys()
            .map(|host_key| {
                let frontend_key = forward
                    .renames
                    .iter()
                    .find(|(from, _)| from == host_key)
                    .map_or_else(|| host_key.clone(), |(_, to)| (*to).to_string());
                (host_key.clone(), frontend_key)
            })
            .collect();
        check_from_forwarding(
            file,
            &raw,
            &mirror.name,
            forward.rust_type,
            &forwarded_fields,
            violations,
        );
    }
    let ts_path = manifest_dir().join(forward.ts_file);
    let ts_source = fs::read_to_string(&ts_path).unwrap_or_else(|e| panic!("read {}: {e}", ts_path.display()));
    let ts_keys = ts_object_keys(&ts_source, forward.ts_type).unwrap_or_else(|| {
        panic!(
            "type {} not found in {}; update the entry for {} in tests/host_wire_mirrors.rs",
            forward.ts_type, forward.ts_file, mirror.name
        )
    });
    let sent_keys: BTreeSet<String> = sent.keys().cloned().collect();
    for key in sent_keys.difference(&ts_keys) {
        violations.push(format!(
            "{file}: {} sends `{key}` to the frontend, but {} in {} never reads it.\n    \
             Fix: use the frontend's key in {} (or read the key in {}).",
            forward.rust_type, forward.ts_type, forward.ts_file, forward.rust_type, forward.ts_type
        ));
    }
    for key in ts_keys.difference(&sent_keys) {
        violations.push(format!(
            "{file}: {} in {} reads `{key}`, but {} never sends it, so the frontend always sees it missing.\n    \
             Fix: add `{key}` to {} and carry it from the host mirror {}.",
            forward.ts_type, forward.ts_file, forward.rust_type, forward.rust_type, mirror.name
        ));
    }
}

fn ts_object_keys(source: &str, ts_type: &str) -> Option<BTreeSet<String>> {
    let start = source
        .find(&format!("type {ts_type} = {{"))
        .or_else(|| source.find(&format!("interface {ts_type} {{")))?;
    let body = &source[start..];
    let open = body.find('{')? + 1;
    let close = matching_brace(&body[open..])?;
    let body = &body[open..open + close];
    Some(
        body.lines()
            .filter_map(|line| line.trim().split_once(':'))
            .map(|(key, _)| key.trim().trim_end_matches('?').to_string())
            .filter(|key| !key.is_empty() && !key.starts_with("//"))
            .collect(),
    )
}

fn matching_brace(rest: &str) -> Option<usize> {
    let mut depth = 1usize;
    for (idx, ch) in rest.char_indices() {
        match ch {
            '{' => depth += 1,
            '}' => {
                depth -= 1;
                if depth == 0 {
                    return Some(idx);
                }
            }
            _ => {}
        }
    }
    None
}

fn check_from_forwarding(
    file: &str,
    raw: &str,
    mirror_name: &str,
    target_name: &str,
    forwarded_fields: &[(String, String)],
    violations: &mut Vec<String>,
) {
    let header = format!("impl From<{mirror_name}> for {target_name}");
    let Some(impl_start) = raw.find(&header) else {
        violations.push(format!(
            "{file}: missing `{header}` to forward host mirror fields to `{target_name}`."
        ));
        return;
    };
    let after_header = &raw[impl_start + header.len()..];
    let Some(open_impl) = after_header.find('{') else {
        violations.push(format!("{file}: malformed `{header}` block."));
        return;
    };
    let impl_rest = &after_header[open_impl + 1..];
    let Some(close_impl) = matching_brace(impl_rest) else {
        violations.push(format!("{file}: unterminated `{header}` block."));
        return;
    };
    let impl_body = &impl_rest[..close_impl];
    let Some(fn_pos) = impl_body.find("fn from(") else {
        violations.push(format!("{file}: `{header}` has no `fn from(...)`."));
        return;
    };
    let params_rest = &impl_body[fn_pos + "fn from(".len()..];
    let Some(colon_pos) = params_rest.find(':') else {
        violations.push(format!("{file}: `{header}` `fn from` parameter could not be parsed."));
        return;
    };
    let param = params_rest[..colon_pos].trim().trim_start_matches("mut ").trim();

    // `fn from` returns `Self`, so the initializer is looked up inside its body.
    let Some(fn_open) = params_rest.find('{') else {
        violations.push(format!("{file}: `{header}` `fn from` has no body."));
        return;
    };
    let fn_body = &params_rest[fn_open + 1..];

    let Some(init_open) = fn_body
        .find("Self {")
        .map(|i| i + "Self {".len())
        .or_else(|| {
            let pat = format!("{target_name} {{");
            fn_body.find(&pat).map(|i| i + pat.len())
        })
    else {
        violations.push(format!(
            "{file}: `{header}` must construct `Self {{ ... }}` forwarding every mirrored field."
        ));
        return;
    };
    let init_rest = &fn_body[init_open..];
    let Some(init_close) = matching_brace(init_rest) else {
        violations.push(format!("{file}: unterminated struct initializer in `{header}`."));
        return;
    };
    let fields = parse_struct_init_fields(&init_rest[..init_close]);
    for (host_key, frontend_key) in forwarded_fields {
        let Some(expr) = fields.get(frontend_key.as_str()) else {
            violations.push(format!(
                "{file}: `{header}` does not initialize `{frontend_key}` from `{param}.{host_key}`."
            ));
            continue;
        };
        if !expr_reads_field(expr, param, host_key) {
            violations.push(format!(
                "{file}: `{header}` initializes `{frontend_key}` as `{expr}` instead of forwarding `{param}.{host_key}`."
            ));
        }
    }
}

fn parse_struct_init_fields(body: &str) -> BTreeMap<String, String> {
    let mut out = BTreeMap::new();
    let mut depth = 0usize;
    let mut start = 0usize;
    let bytes = body.as_bytes();
    for i in 0..=bytes.len() {
        let at_end = i == bytes.len();
        if !at_end {
            match bytes[i] {
                b'{' | b'(' | b'[' => depth += 1,
                b'}' | b')' | b']' => depth = depth.saturating_sub(1),
                _ => {}
            }
        }
        if at_end || (bytes[i] == b',' && depth == 0) {
            let entry = body[start..i].trim();
            if !entry.is_empty() && !entry.starts_with("//") {
                if let Some((name, expr)) = entry.split_once(':') {
                    out.insert(name.trim().to_string(), expr.trim().to_string());
                }
            }
            start = i + 1;
        }
    }
    out
}

fn expr_reads_field(expr: &str, param: &str, field: &str) -> bool {
    let needle = format!("{param}.{field}");
    let mut rest = expr;
    while let Some(pos) = rest.find(&needle) {
        let before_ok = rest[..pos]
            .chars()
            .next_back()
            .map_or(true, |c| !(c.is_ascii_alphanumeric() || c == '_'));
        let after = &rest[pos + needle.len()..];
        let after_ok = after
            .chars()
            .next()
            .map_or(true, |c| !(c.is_ascii_alphanumeric() || c == '_'));
        if before_ok && after_ok {
            return true;
        }
        rest = &rest[pos + 1..];
    }
    false
}

#[test]
fn from_forwarding_catches_dropped_suggested_action() {
    let fields = vec![
        ("code".to_string(), "code".to_string()),
        ("suggested_action".to_string(), "suggested_action".to_string()),
    ];
    let valid = r#"
impl From<HostError> for PresenceCommandError {
    fn from(host: HostError) -> Self {
        Self {
            code: host.code,
            suggested_action: host.suggested_action,
        }
    }
}
"#;
    let mut ok_violations = Vec::new();
    check_from_forwarding("src/presence.rs", valid, "HostError", "PresenceCommandError", &fields, &mut ok_violations);
    assert!(ok_violations.is_empty(), "valid From produced violations: {ok_violations:?}");

    let dropped = r#"
impl From<HostError> for PresenceCommandError {
    fn from(host: HostError) -> Self {
        Self {
            code: host.code,
            suggested_action: None,
        }
    }
}
"#;
    let mut dropped_violations = Vec::new();
    check_from_forwarding("src/presence.rs", dropped, "HostError", "PresenceCommandError", &fields, &mut dropped_violations);
    assert!(
        dropped_violations.iter().any(|v| v.contains("suggested_action")),
        "expected suggested_action violation, got: {dropped_violations:?}"
    );
}

fn enum_values(item: &Item) -> BTreeSet<String> {
    item.wire_names(true).into_keys().collect()
}

#[test]
fn host_wire_mirrors_match_the_go_host_types() {
    let root = manifest_dir();
    let fixtures = load_fixtures();
    let mut paths = Vec::new();
    rust_sources(&root.join("src"), &mut paths);

    let mut sources: BTreeMap<String, Source> = BTreeMap::new();
    let mut violations = Vec::new();
    let mut entries = BTreeMap::new();
    for entry in catalog::MIRRORS.iter().chain(local::LOCAL_TYPES) {
        if entries.insert((entry.file, entry.rust_type), entry).is_some() {
            violations.push(format!("{}: duplicate binding for {}", entry.file, entry.rust_type));
        }
    }
    for path in paths {
        let relative = path.strip_prefix(&root).unwrap().to_string_lossy().replace('\\', "/");
        let Some(text) = production_source(&path) else { continue };
        let source = Source { items: parse_items(&text) };
        for item in source.items.iter().filter(|item| item.derives("Deserialize")) {
            let registered = entries.contains_key(&(relative.as_str(), item.name.as_str()));
            if !registered {
                violations.push(format!(
                    "{relative}: {} derives Deserialize but has no entry in \
                     tests/host_wire_mirrors/. Every type the shell reads from the \
                     engine must be checked against the Go type the host writes.\n    \
                     Fix: add the Go type to {GO_FIXTURE_TEST}, refresh with \
                     UPDATE_RUST_HOST_WIRE_FIXTURES=1 ./task test:contract -- ./test/contract/wire/..., and bind \
                     {} to that fixture; or register it as NotHostWire with the reason.",
                    item.name, item.name
                ));
            }
        }
        sources.insert(relative, source);
    }

    for entry in entries.into_values() {
        let Some(item) = sources.get(entry.file).and_then(|source| source.item(entry.rust_type)) else {
            violations.push(format!(
                "{}: {} is registered in the mirror catalog but no longer found.\n    \
                 Fix: update or remove its entry in tests/host_wire_mirrors/.",
                entry.file, entry.rust_type
            ));
            continue;
        };
        let source = &sources[entry.file];
        match &entry.binding {
            Binding::Mirror { fixture, ignored, forward } => {
                let (go_type, examples) = fixture_examples(&fixtures, fixture);
                let mut check = MirrorCheck {
                    file: entry.file,
                    source,
                    go_type,
                    violations: &mut violations,
                };
                check.compare(item, "", &examples, ignored);
                if let Some(forward) = forward {
                    check_forward(entry.file, source, item, forward, &mut violations);
                }
            }
            Binding::Vocabulary { vocabulary } => {
                let host: BTreeSet<String> = fixtures["vocabularies"][vocabulary]
                    .as_array()
                    .unwrap_or_else(|| panic!("{FIXTURES} has no vocabulary {vocabulary:?}"))
                    .iter()
                    .map(|value| value.as_str().unwrap().to_string())
                    .collect();
                let rust = enum_values(item);
                if rust != host {
                    violations.push(format!(
                        "{}: {} variants must equal the host vocabulary {vocabulary}.\n    \
                         missing in Rust: {:?}; unknown to the host: {:?}\n    \
                         Fix: make the enum's serde names match the Go vocabulary.",
                        entry.file,
                        entry.rust_type,
                        host.difference(&rust).collect::<Vec<_>>(),
                        rust.difference(&host).collect::<Vec<_>>()
                    ));
                }
            }
            Binding::ObservedValues { fixture, field } => {
                let (go_type, examples) = fixture_examples(&fixtures, fixture);
                let rust = enum_values(item);
                for value in examples.iter().filter_map(|example| example[field].as_str()) {
                    if !rust.contains(value) {
                        violations.push(format!(
                            "{}: {} has no variant for `{value}`, which {go_type} writes in `{field}`.\n    \
                             Fix: add the variant so the shell can read the record.",
                            entry.file, entry.rust_type
                        ));
                    }
                }
            }
            Binding::NotHostWire { reason } => {
                assert!(!reason.is_empty(), "{}: NotHostWire needs a reason", entry.rust_type);
            }
        }
    }

    violations.sort();
    violations.dedup();
    assert!(
        violations.is_empty(),
        "Rule: every Rust type in lycaon-den/src-tauri that reads engine output must match the Go host type, \
         field for field, and pass every field the frontend reads through unchanged. A misnamed field \
         deserializes as empty and drops host data without an error.\n\n{} violation(s):\n  - {}",
        violations.len(),
        violations.join("\n  - ")
    );
}
