use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};

#[derive(Debug, Clone, PartialEq)]
pub(super) enum Kind {
    Struct,
    Enum,
}

#[derive(Debug, Clone)]
pub(super) struct Field {
    rust_name: String,
    pub(super) ty: String,
    attrs: Vec<String>,
}

#[derive(Debug, Clone)]
pub(super) struct Item {
    pub(super) name: String,
    pub(super) kind: Kind,
    attrs: Vec<String>,
    members: Vec<Field>,
}

impl Item {
    pub(super) fn derives(&self, name: &str) -> bool {
        self.attrs
            .iter()
            .any(|attr| attr.starts_with("#[derive(") && attr.contains(name))
    }

    fn serde_attr(&self, key: &str) -> Option<String> {
        serde_value(&self.attrs, key)
    }

    fn wire_name(&self, member: &Field) -> String {
        if let Some(rename) = serde_value(&member.attrs, "rename") {
            return rename;
        }
        match self.serde_attr("rename_all").as_deref() {
            None => member.rust_name.clone(),
            Some("snake_case") => snake_case(&member.rust_name),
            Some("lowercase") => member.rust_name.to_lowercase(),
            Some(other) => panic!(
                "{}: rename_all = {other:?} is not modeled by host_wire_mirrors.rs; teach wire_name it",
                self.name
            ),
        }
    }

    /// Keys serde reads (`de`) or writes (`!de`).
    pub(super) fn wire_names(&self, de: bool) -> BTreeMap<String, Field> {
        let mut names = BTreeMap::new();
        for member in &self.members {
            if has_serde_flag(&member.attrs, "flatten") {
                panic!(
                    "{}.{}: #[serde(flatten)] is not modeled by host_wire_mirrors.rs; mirror the host keys explicitly",
                    self.name, member.rust_name
                );
            }
            let skip = if de { "skip_deserializing" } else { "skip_serializing" };
            if has_serde_flag(&member.attrs, "skip") || has_serde_flag(&member.attrs, skip) {
                continue;
            }
            names.insert(self.wire_name(member), member.clone());
        }
        names
    }
}

fn serde_value(attrs: &[String], key: &str) -> Option<String> {
    let needle = format!("{key} = \"");
    attrs
        .iter()
        .filter(|attr| attr.starts_with("#[serde("))
        .find_map(|attr| {
            let start = attr.find(&needle)? + needle.len();
            let end = attr[start..].find('"')? + start;
            Some(attr[start..end].to_string())
        })
}

fn has_serde_flag(attrs: &[String], flag: &str) -> bool {
    attrs.iter().filter(|attr| attr.starts_with("#[serde(")).any(|attr| {
        attr["#[serde(".len()..attr.len() - 2]
            .split(',')
            .any(|part| part.trim() == flag)
    })
}

fn snake_case(value: &str) -> String {
    let mut out = String::new();
    for (i, ch) in value.chars().enumerate() {
        if ch.is_uppercase() {
            if i > 0 {
                out.push('_');
            }
            out.extend(ch.to_lowercase());
        } else {
            out.push(ch);
        }
    }
    out
}

pub(super) fn manifest_dir() -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
}

pub(super) fn rust_sources(dir: &Path, out: &mut Vec<PathBuf>) {
    let mut entries: Vec<_> = fs::read_dir(dir)
        .unwrap_or_else(|e| panic!("read {}: {e}", dir.display()))
        .map(|entry| entry.expect("dir entry").path())
        .collect();
    entries.sort();
    for path in entries {
        if path.is_dir() {
            rust_sources(&path, out);
        } else if path.extension().is_some_and(|ext| ext == "rs") {
            out.push(path);
        }
    }
}

/// Production source: unit-test modules and test-only files are not mirrors.
pub(super) fn production_source(path: &Path) -> Option<String> {
    if path.file_name().is_some_and(|name| name == "tests.rs") {
        return None;
    }
    let raw = fs::read_to_string(path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()));
    Some(match raw.find("#[cfg(test)]\nmod tests {") {
        Some(end) => raw[..end].to_string(),
        None => raw,
    })
}

fn item_header(line: &str) -> Option<(Kind, String)> {
    let mut words = line.split_whitespace().peekable();
    while let Some(word) = words.next() {
        let kind = match word {
            "struct" => Kind::Struct,
            "enum" => Kind::Enum,
            w if w == "pub" || w.starts_with("pub(") => continue,
            _ => return None,
        };
        let name: String = words
            .next()?
            .chars()
            .take_while(|c| c.is_alphanumeric() || *c == '_')
            .collect();
        return Some((kind, name));
    }
    None
}

pub(super) fn parse_items(source: &str) -> Vec<Item> {
    let lines: Vec<&str> = source.lines().collect();
    let mut items = Vec::new();
    let mut attrs: Vec<String> = Vec::new();
    let mut i = 0;
    while i < lines.len() {
        let line = lines[i].trim();
        i += 1;
        if line.starts_with("#[") {
            attrs.push(collect_attr(line, &lines, &mut i));
            continue;
        }
        if line.starts_with("//") || line.is_empty() {
            continue;
        }
        let Some((kind, name)) = item_header(line) else {
            attrs.clear();
            continue;
        };
        let mut members = Vec::new();
        if line.ends_with('{') {
            members = parse_body(&kind, &lines, &mut i);
        }
        items.push(Item {
            name,
            kind,
            attrs: std::mem::take(&mut attrs),
            members,
        });
    }
    items
}

fn collect_attr(first: &str, lines: &[&str], i: &mut usize) -> String {
    let mut attr = first.to_string();
    while attr.matches('[').count() > attr.matches(']').count() && *i < lines.len() {
        attr.push(' ');
        attr.push_str(lines[*i].trim());
        *i += 1;
    }
    attr
}

fn parse_body(kind: &Kind, lines: &[&str], i: &mut usize) -> Vec<Field> {
    let mut members = Vec::new();
    let mut attrs = Vec::new();
    let mut depth = 1usize;
    while *i < lines.len() && depth > 0 {
        let line = lines[*i].trim();
        *i += 1;
        let at_top = depth == 1;
        depth += line.matches('{').count();
        depth = depth.saturating_sub(line.matches('}').count());
        if !at_top || line.starts_with("//") || line.is_empty() || line == "}" {
            continue;
        }
        if line.starts_with("#[") {
            attrs.push(collect_attr(line, lines, i));
            continue;
        }
        let declaration = line
            .trim_start_matches("pub(crate) ")
            .trim_start_matches("pub(super) ")
            .trim_start_matches("pub ");
        let (name, ty) = match kind {
            Kind::Struct => match declaration.split_once(':') {
                Some((name, ty)) => (name.trim(), ty.trim().trim_end_matches(',')),
                None => continue,
            },
            Kind::Enum => {
                let name = declaration
                    .split(|c: char| !(c.is_alphanumeric() || c == '_'))
                    .next()
                    .unwrap_or_default();
                (name, "")
            }
        };
        members.push(Field {
            rust_name: name.to_string(),
            ty: ty.to_string(),
            attrs: std::mem::take(&mut attrs),
        });
    }
    members
}

pub(super) struct Source {
    pub(super) items: Vec<Item>,
}

impl Source {
    pub(super) fn item(&self, name: &str) -> Option<&Item> {
        self.items.iter().find(|item| item.name == name)
    }
}

#[test]
fn source_parser_reads_serde_names() {
    use super::enum_values;
    use std::collections::BTreeSet;

    let items = parse_items(
        "#[derive(Debug, Deserialize)]\n#[serde(rename_all = \"snake_case\")]\npub(super) struct Probe {\n    \
         /// Doc.\n    #[serde(rename = \"error\")]\n    message: String,\n    #[serde(default)]\n    \
         actions: Vec<String>,\n    #[serde(skip)]\n    local: u8,\n}\n\n#[derive(Deserialize)]\nenum Phase {\n    \
         UpgradeSnapshot,\n    Ready,\n}\n",
    );
    let probe = &items[0];
    assert!(probe.derives("Deserialize"));
    assert_eq!(
        probe.wire_names(true).into_keys().collect::<Vec<_>>(),
        vec!["actions".to_string(), "error".to_string()]
    );
    assert_eq!(
        enum_values(&Item {
            attrs: vec!["#[serde(rename_all = \"snake_case\")]".into()],
            ..items[1].clone()
        }),
        BTreeSet::from(["upgrade_snapshot".to_string(), "ready".to_string()])
    );
}
