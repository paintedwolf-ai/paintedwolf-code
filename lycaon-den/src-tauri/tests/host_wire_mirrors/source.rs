use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};

#[derive(Debug, Clone, PartialEq, Eq)]
pub(super) enum Kind {
    Struct,
    Enum,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum Token {
    Ident(String),
    Str(String),
    Punct(char),
}

#[derive(Debug, Clone)]
struct Attr {
    tokens: Vec<Token>,
}

#[derive(Debug, Clone)]
pub(super) struct Field {
    rust_name: String,
    pub(super) ty: String,
    attrs: Vec<Attr>,
}

#[derive(Debug, Clone)]
pub(super) struct Item {
    pub(super) name: String,
    pub(super) kind: Kind,
    attrs: Vec<Attr>,
    members: Vec<Field>,
}

impl Item {
    pub(super) fn derives(&self, name: &str) -> bool {
        self.attrs.iter().any(|attr| {
            let Some(inner) = attr_group(&attr.tokens, "derive") else {
                return false;
            };
            split_top_level_commas(inner).into_iter().any(|path| {
                path.iter()
                    .rev()
                    .find_map(|tok| match tok {
                        Token::Ident(ident) => Some(ident.as_str()),
                        _ => None,
                    })
                    == Some(name)
            })
        })
    }

    fn wire_name(&self, member: &Field, de: bool) -> String {
        if let Some(rename) = serde_key_value(&member.attrs, "rename", de) {
            return rename;
        }
        match serde_key_value(&self.attrs, "rename_all", de).as_deref() {
            None => member.rust_name.clone(),
            Some("snake_case") => snake_case(&member.rust_name),
            Some("lowercase") => member.rust_name.to_lowercase(),
            Some("camelCase") => camel_case(&member.rust_name),
            Some("kebab-case") => snake_case(&member.rust_name).replace('_', "-"),
            Some(other) => panic!(
                "{}: rename_all = {other:?} is not modeled by host_wire_mirrors.rs; teach wire_name it",
                self.name
            ),
        }
    }

    /// Keys serde reads (`de`) or writes (`!de`).
    pub(super) fn wire_names(&self, de: bool) -> BTreeMap<String, Field> {
        let mut names: BTreeMap<String, Field> = BTreeMap::new();
        for member in &self.members {
            if has_serde_flag(&member.attrs, "flatten") {
                panic!(
                    "{}.{}: #[serde(flatten)] is not modeled by host_wire_mirrors.rs; mirror the host keys explicitly",
                    self.name, member.rust_name
                );
            }
            let skip = if de {
                "skip_deserializing"
            } else {
                "skip_serializing"
            };
            if has_serde_flag(&member.attrs, "skip") || has_serde_flag(&member.attrs, skip) {
                continue;
            }
            let wire = self.wire_name(member, de);
            if let Some(prev) = names.insert(wire.clone(), member.clone()) {
                panic!(
                    "{}: duplicate serde wire key {wire:?} for members `{}` and `{}`",
                    self.name, prev.rust_name, member.rust_name
                );
            }
        }
        names
    }
}

fn attr_group<'a>(tokens: &'a [Token], name: &str) -> Option<&'a [Token]> {
    if matches!(
        (tokens.first(), tokens.get(1), tokens.last()),
        (
            Some(Token::Ident(ident)),
            Some(Token::Punct('(')),
            Some(Token::Punct(')'))
        ) if ident.as_str() == name
    ) {
        Some(&tokens[2..tokens.len() - 1])
    } else {
        None
    }
}

fn split_top_level_commas(tokens: &[Token]) -> Vec<&[Token]> {
    let mut parts = Vec::new();
    let mut start = 0;
    let mut depth = 0usize;
    for (idx, tok) in tokens.iter().enumerate() {
        match tok {
            Token::Punct('(' | '[' | '{') => depth += 1,
            Token::Punct(')' | ']' | '}') => depth = depth.saturating_sub(1),
            Token::Punct(',') if depth == 0 => {
                if start < idx {
                    parts.push(&tokens[start..idx]);
                }
                start = idx + 1;
            }
            _ => {}
        }
    }
    if start < tokens.len() {
        parts.push(&tokens[start..]);
    }
    parts
}

fn serde_key_value(attrs: &[Attr], key: &str, de: bool) -> Option<String> {
    let direction = if de { "deserialize" } else { "serialize" };
    for attr in attrs {
        let Some(inner) = attr_group(&attr.tokens, "serde") else {
            continue;
        };
        for item in split_top_level_commas(inner) {
            match item {
                [Token::Ident(k), Token::Punct('='), Token::Str(val)] if k.as_str() == key => {
                    return Some(val.clone());
                }
                [Token::Ident(k), Token::Punct('('), rest @ .., Token::Punct(')')]
                    if k.as_str() == key =>
                {
                    for sub in split_top_level_commas(rest) {
                        if let [Token::Ident(dir), Token::Punct('='), Token::Str(val)] = sub {
                            if dir.as_str() == direction {
                                return Some(val.clone());
                            }
                        }
                    }
                }
                _ => {}
            }
        }
    }
    None
}

fn has_serde_flag(attrs: &[Attr], flag: &str) -> bool {
    attrs.iter().any(|attr| {
        let Some(inner) = attr_group(&attr.tokens, "serde") else {
            return false;
        };
        split_top_level_commas(inner)
            .into_iter()
            .any(|item| matches!(item, [Token::Ident(ident)] if ident.as_str() == flag))
    })
}

fn is_cfg_test(attrs: &[Attr]) -> bool {
    attrs.iter().any(|attr| {
        let Some(inner) = attr_group(&attr.tokens, "cfg") else {
            return false;
        };
        cfg_expr_is_test(inner)
    })
}

fn cfg_expr_is_test(tokens: &[Token]) -> bool {
    let parts = split_top_level_commas(tokens);
    parts.len() == 1 && cfg_part_is_test(parts[0])
}

fn cfg_part_is_test(part: &[Token]) -> bool {
    match part {
        [Token::Ident(ident)] => ident.as_str() == "test",
        [Token::Ident(op), Token::Punct('('), inner @ .., Token::Punct(')')]
            if op.as_str() == "all" =>
        {
            split_top_level_commas(inner)
                .into_iter()
                .any(cfg_part_is_test)
        }
        [Token::Ident(op), Token::Punct('('), inner @ .., Token::Punct(')')]
            if op.as_str() == "any" =>
        {
            let parts = split_top_level_commas(inner);
            !parts.is_empty() && parts.into_iter().all(cfg_part_is_test)
        }
        [Token::Ident(op), Token::Punct('('), .., Token::Punct(')')] if op.as_str() == "not" => {
            false
        }
        _ => false,
    }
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

fn camel_case(value: &str) -> String {
    let mut out = String::new();
    let mut upper_next = false;
    for ch in value.chars() {
        if ch == '_' {
            upper_next = true;
        } else if upper_next {
            out.extend(ch.to_uppercase());
            upper_next = false;
        } else {
            out.push(ch);
        }
    }
    out
}

fn tokenize(src: &str) -> Vec<Token> {
    let bytes = src.as_bytes();
    let mut tokens = Vec::new();
    let mut i = 0;

    while i < bytes.len() {
        let b = bytes[i];
        if b.is_ascii_whitespace() {
            i += 1;
            continue;
        }
        // Line comment.
        if b == b'/' && bytes.get(i + 1) == Some(&b'/') {
            i += 2;
            while i < bytes.len() && bytes[i] != b'\n' {
                i += 1;
            }
            continue;
        }
        // Nested block comment.
        if b == b'/' && bytes.get(i + 1) == Some(&b'*') {
            i += 2;
            let mut depth = 1usize;
            while i < bytes.len() && depth > 0 {
                if bytes[i] == b'/' && bytes.get(i + 1) == Some(&b'*') {
                    depth += 1;
                    i += 2;
                } else if bytes[i] == b'*' && bytes.get(i + 1) == Some(&b'/') {
                    depth -= 1;
                    i += 2;
                } else {
                    i += 1;
                }
            }
            continue;
        }
        // Raw string literal: r"...", r#"..."#, br#"..."#, cr#"..."#.
        if let Some((raw_str, next_i)) = lex_raw_string(src, i) {
            tokens.push(Token::Str(raw_str));
            i = next_i;
            continue;
        }
        // Raw identifier: r#ident.
        if b == b'r'
            && bytes.get(i + 1) == Some(&b'#')
            && bytes
                .get(i + 2)
                .is_some_and(|c| c.is_ascii_alphabetic() || *c == b'_')
        {
            i += 2;
            let start = i;
            while i < bytes.len() && (bytes[i].is_ascii_alphanumeric() || bytes[i] == b'_') {
                i += 1;
            }
            tokens.push(Token::Ident(src[start..i].to_string()));
            continue;
        }
        // Byte/C string literal: b"...", c"...".
        if (b == b'b' || b == b'c') && bytes.get(i + 1) == Some(&b'"') {
            let (val, next_i) = lex_quoted_string(src, i + 1);
            tokens.push(Token::Str(val));
            i = next_i;
            continue;
        }
        // Byte char literal: b'x', b'\''.
        if b == b'b' && bytes.get(i + 1) == Some(&b'\'') {
            if let Some((val, next_i)) = lex_char_literal(src, i + 1) {
                tokens.push(Token::Str(val));
                i = next_i;
                continue;
            }
        }
        // Normal string literal.
        if b == b'"' {
            let (val, next_i) = lex_quoted_string(src, i);
            tokens.push(Token::Str(val));
            i = next_i;
            continue;
        }
        // Char literal vs lifetime.
        if b == b'\'' {
            if let Some((val, next_i)) = lex_char_literal(src, i) {
                tokens.push(Token::Str(val));
                i = next_i;
                continue;
            }
            tokens.push(Token::Punct('\''));
            i += 1;
            continue;
        }
        // Identifier.
        if b.is_ascii_alphabetic() || b == b'_' {
            let start = i;
            i += 1;
            while i < bytes.len() && (bytes[i].is_ascii_alphanumeric() || bytes[i] == b'_') {
                i += 1;
            }
            tokens.push(Token::Ident(src[start..i].to_string()));
            continue;
        }
        // Numeric literal.
        if b.is_ascii_digit() {
            i += 1;
            while i < bytes.len() && (bytes[i].is_ascii_alphanumeric() || bytes[i] == b'_') {
                i += 1;
            }
            continue;
        }
        if b.is_ascii() {
            tokens.push(Token::Punct(b as char));
            i += 1;
        } else {
            let ch = src[i..].chars().next().unwrap();
            i += ch.len_utf8();
        }
    }
    tokens
}

fn lex_raw_string(src: &str, start: usize) -> Option<(String, usize)> {
    let bytes = src.as_bytes();
    let mut i = start;
    if bytes[i] == b'b' || bytes[i] == b'c' {
        i += 1;
    }
    if bytes.get(i) != Some(&b'r') {
        return None;
    }
    i += 1;
    let mut hashes = 0usize;
    while bytes.get(i) == Some(&b'#') {
        hashes += 1;
        i += 1;
    }
    if bytes.get(i) != Some(&b'"') {
        return None;
    }
    i += 1;
    let content_start = i;
    while i < bytes.len() {
        if bytes[i] == b'"' {
            let mut matched = 0;
            while matched < hashes && bytes.get(i + 1 + matched) == Some(&b'#') {
                matched += 1;
            }
            if matched == hashes {
                return Some((src[content_start..i].to_string(), i + 1 + hashes));
            }
        }
        i += 1;
    }
    Some((src[content_start..].to_string(), bytes.len()))
}

fn lex_quoted_string(src: &str, quote_pos: usize) -> (String, usize) {
    let mut out = String::new();
    let mut chars = src[quote_pos + 1..].char_indices();
    while let Some((off, ch)) = chars.next() {
        match ch {
            '"' => return (out, quote_pos + 1 + off + 1),
            '\\' => {
                if let Some((_, esc)) = chars.next() {
                    match esc {
                        'n' => out.push('\n'),
                        'r' => out.push('\r'),
                        't' => out.push('\t'),
                        '0' => out.push('\0'),
                        '\\' => out.push('\\'),
                        '"' => out.push('"'),
                        other => out.push(other),
                    }
                }
            }
            other => out.push(other),
        }
    }
    (out, src.len())
}

fn lex_char_literal(src: &str, quote_pos: usize) -> Option<(String, usize)> {
    let rest = &src[quote_pos + 1..];
    let mut chars = rest.char_indices();
    let (_, first) = chars.next()?;
    if first == '\'' || first == '\n' || first == '\r' {
        return None;
    }
    if first == '\\' {
        let mut content = String::from("\\");
        for (off, ch) in chars {
            if ch == '\'' {
                return Some((content, quote_pos + 1 + off + 1));
            }
            if ch == '\n' || ch == '\r' {
                return None;
            }
            content.push(ch);
        }
        return None;
    }
    let (end_off, closing) = chars.next()?;
    if closing == '\'' {
        Some((first.to_string(), quote_pos + 1 + end_off + 1))
    } else {
        None
    }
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

/// Production source: unit-test files are skipped; `#[cfg(test)]` items and
/// modules inside production files are skipped syntax-aware during parsing.
pub(super) fn production_source(path: &Path) -> Option<String> {
    if path.file_name().is_some_and(|name| name == "tests.rs") {
        return None;
    }
    let raw = fs::read_to_string(path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()));
    Some(raw)
}

pub(super) fn parse_items(source: &str) -> Vec<Item> {
    let tokens = tokenize(source);
    let mut items = Vec::new();
    let mut i = 0;
    parse_block(&tokens, &mut i, &mut items);
    items
}

fn skip_balanced(tokens: &[Token], i: &mut usize, open: char, close: char) {
    if tokens.get(*i) != Some(&Token::Punct(open)) {
        return;
    }
    *i += 1;
    let mut depth = 1usize;
    while *i < tokens.len() && depth > 0 {
        match tokens[*i] {
            Token::Punct(c) if c == open => depth += 1,
            Token::Punct(c) if c == close => depth -= 1,
            _ => {}
        }
        *i += 1;
    }
}

fn parse_outer_attr(tokens: &[Token], i: &mut usize) -> Option<Attr> {
    if tokens.get(*i) != Some(&Token::Punct('#')) || tokens.get(*i + 1) != Some(&Token::Punct('['))
    {
        return None;
    }
    let start = *i + 2;
    *i += 1;
    skip_balanced(tokens, i, '[', ']');
    let end = (*i).saturating_sub(1).max(start);
    Some(Attr {
        tokens: tokens[start..end].to_vec(),
    })
}

fn skip_item_or_stmt(tokens: &[Token], i: &mut usize) {
    while *i < tokens.len() {
        match tokens[*i] {
            Token::Punct(';') => {
                *i += 1;
                return;
            }
            Token::Punct('{') => {
                skip_balanced(tokens, i, '{', '}');
                return;
            }
            Token::Punct('}') => return,
            Token::Punct('(') => skip_balanced(tokens, i, '(', ')'),
            Token::Punct('[') => skip_balanced(tokens, i, '[', ']'),
            _ => *i += 1,
        }
    }
}

fn peek_after_visibility(tokens: &[Token], mut pos: usize) -> usize {
    if matches!(tokens.get(pos), Some(Token::Ident(id)) if id.as_str() == "pub") {
        pos += 1;
        if tokens.get(pos) == Some(&Token::Punct('(')) {
            skip_balanced(tokens, &mut pos, '(', ')');
        }
    }
    pos
}

fn parse_block(tokens: &[Token], i: &mut usize, items: &mut Vec<Item>) {
    let mut attrs: Vec<Attr> = Vec::new();
    while *i < tokens.len() {
        if tokens[*i] == Token::Punct('}') {
            break;
        }
        // Inner attribute `#![...]` applies to enclosing module/file, not next item.
        if tokens[*i] == Token::Punct('#')
            && tokens.get(*i + 1) == Some(&Token::Punct('!'))
            && tokens.get(*i + 2) == Some(&Token::Punct('['))
        {
            *i += 2;
            skip_balanced(tokens, i, '[', ']');
            continue;
        }
        if let Some(attr) = parse_outer_attr(tokens, i) {
            attrs.push(attr);
            continue;
        }
        if is_cfg_test(&attrs) {
            attrs.clear();
            skip_item_or_stmt(tokens, i);
            continue;
        }
        let after_vis = peek_after_visibility(tokens, *i);
        let kind = match tokens.get(after_vis) {
            Some(Token::Ident(id)) if id.as_str() == "struct" => Some(Kind::Struct),
            Some(Token::Ident(id)) if id.as_str() == "enum" => Some(Kind::Enum),
            _ => None,
        };
        if let Some(kind) = kind {
            *i = after_vis + 1;
            let Some(Token::Ident(name)) = tokens.get(*i).cloned() else {
                attrs.clear();
                continue;
            };
            *i += 1;
            // Skip generics and where-clauses until `{`, `(`, or `;`.
            while *i < tokens.len() {
                match tokens[*i] {
                    Token::Punct('{') | Token::Punct('(') | Token::Punct(';') => break,
                    Token::Punct('<') => skip_balanced(tokens, i, '<', '>'),
                    _ => *i += 1,
                }
            }
            let members = match tokens.get(*i) {
                Some(Token::Punct('{')) => {
                    *i += 1;
                    let members = match kind {
                        Kind::Struct => parse_struct_fields(tokens, i),
                        Kind::Enum => parse_enum_variants(tokens, i),
                    };
                    if tokens.get(*i) == Some(&Token::Punct('}')) {
                        *i += 1;
                    }
                    members
                }
                Some(Token::Punct('(')) => {
                    skip_balanced(tokens, i, '(', ')');
                    while *i < tokens.len() && tokens[*i] != Token::Punct(';') {
                        *i += 1;
                    }
                    if tokens.get(*i) == Some(&Token::Punct(';')) {
                        *i += 1;
                    }
                    Vec::new()
                }
                Some(Token::Punct(';')) => {
                    *i += 1;
                    Vec::new()
                }
                _ => Vec::new(),
            };
            items.push(Item {
                name,
                kind,
                attrs: std::mem::take(&mut attrs),
                members,
            });
            continue;
        }
        attrs.clear();
        if tokens[*i] == Token::Punct('{') {
            *i += 1;
            parse_block(tokens, i, items);
            if tokens.get(*i) == Some(&Token::Punct('}')) {
                *i += 1;
            }
        } else {
            *i += 1;
        }
    }
}

fn parse_struct_fields(tokens: &[Token], i: &mut usize) -> Vec<Field> {
    let mut fields = Vec::new();
    let mut attrs = Vec::new();
    while *i < tokens.len() && tokens[*i] != Token::Punct('}') {
        if let Some(attr) = parse_outer_attr(tokens, i) {
            attrs.push(attr);
            continue;
        }
        let skip_field = is_cfg_test(&attrs);
        *i = peek_after_visibility(tokens, *i);
        let Some(Token::Ident(name)) = tokens.get(*i).cloned() else {
            attrs.clear();
            *i += 1;
            continue;
        };
        *i += 1;
        if tokens.get(*i) != Some(&Token::Punct(':')) {
            attrs.clear();
            continue;
        }
        *i += 1;
        let ty_start = *i;
        let mut angle = 0usize;
        let mut paren = 0usize;
        let mut bracket = 0usize;
        while *i < tokens.len() {
            match tokens[*i] {
                Token::Punct('<') => angle += 1,
                Token::Punct('>') => angle = angle.saturating_sub(1),
                Token::Punct('(') => paren += 1,
                Token::Punct(')') => paren = paren.saturating_sub(1),
                Token::Punct('[') => bracket += 1,
                Token::Punct(']') => bracket = bracket.saturating_sub(1),
                Token::Punct(',') if angle == 0 && paren == 0 && bracket == 0 => break,
                Token::Punct('}') if angle == 0 && paren == 0 && bracket == 0 => break,
                _ => {}
            }
            *i += 1;
        }
        let ty = format_type(&tokens[ty_start..*i]);
        if tokens.get(*i) == Some(&Token::Punct(',')) {
            *i += 1;
        }
        let field_attrs = std::mem::take(&mut attrs);
        if !skip_field {
            fields.push(Field {
                rust_name: name,
                ty,
                attrs: field_attrs,
            });
        }
    }
    fields
}

fn parse_enum_variants(tokens: &[Token], i: &mut usize) -> Vec<Field> {
    let mut variants = Vec::new();
    let mut attrs = Vec::new();
    while *i < tokens.len() && tokens[*i] != Token::Punct('}') {
        if let Some(attr) = parse_outer_attr(tokens, i) {
            attrs.push(attr);
            continue;
        }
        let skip_variant = is_cfg_test(&attrs);
        let Some(Token::Ident(name)) = tokens.get(*i).cloned() else {
            attrs.clear();
            *i += 1;
            continue;
        };
        *i += 1;
        // Skip optional tuple/struct payload and discriminant up to `,` or `}`.
        while *i < tokens.len() {
            match tokens[*i] {
                Token::Punct('(') => skip_balanced(tokens, i, '(', ')'),
                Token::Punct('{') => skip_balanced(tokens, i, '{', '}'),
                Token::Punct('[') => skip_balanced(tokens, i, '[', ']'),
                Token::Punct(',') => {
                    *i += 1;
                    break;
                }
                Token::Punct('}') => break,
                _ => *i += 1,
            }
        }
        let variant_attrs = std::mem::take(&mut attrs);
        if !skip_variant {
            variants.push(Field {
                rust_name: name,
                ty: String::new(),
                attrs: variant_attrs,
            });
        }
    }
    variants
}

fn format_type(tokens: &[Token]) -> String {
    let mut out = String::new();
    for tok in tokens {
        match tok {
            Token::Ident(id) => out.push_str(id),
            Token::Str(s) => {
                out.push('"');
                out.push_str(s);
                out.push('"');
            }
            Token::Punct(c) => out.push(*c),
        }
    }
    out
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
        "#[derive(Debug, serde::Deserialize)]\n#[serde(rename_all=\"snake_case\")]\npub(super) struct Probe {\n    \
         /// Doc.\n    #[serde(rename=\"error\")]\n    message: String,\n    #[serde(default)]\n    \
         actions: Vec<String>,\n    #[serde(rename(deserialize = \"in_key\", serialize = \"out_key\"))]\n    \
         mapped: Option<String>,\n    #[serde(skip)]\n    local: u8,\n}\n\n#[derive(Deserialize)]\n\
         #[serde(rename_all = \"snake_case\")]\nenum Phase {\n    \
         UpgradeSnapshot,\n    Ready,\n}\n",
    );
    let probe = &items[0];
    assert!(probe.derives("Deserialize"));
    assert_eq!(
        probe.wire_names(true).into_keys().collect::<Vec<_>>(),
        vec![
            "actions".to_string(),
            "error".to_string(),
            "in_key".to_string()
        ]
    );
    assert_eq!(
        probe.wire_names(false).into_keys().collect::<Vec<_>>(),
        vec![
            "actions".to_string(),
            "error".to_string(),
            "out_key".to_string()
        ]
    );
    assert_eq!(
        enum_values(&items[1]),
        BTreeSet::from(["upgrade_snapshot".to_string(), "ready".to_string()])
    );
}

#[test]
fn source_parser_discovers_production_structs_after_cfg_test_modules() {
    let items = parse_items(
        r##"
#[derive(Deserialize)]
struct BeforeTests {
    ok: bool,
}

#[cfg(all(test, unix))]
mod tests {
    #[derive(Deserialize)]
    struct TestOnly {
        raw: &'static str,
    }
    fn braces_in_literals() {
        let _ = r#"}"#;
        let _ = '}';
    }
}

#[cfg(any(target_os = "linux", test))]
#[derive(Deserialize)]
struct LinuxOrTest {
    flag: bool,
}

#[derive(Deserialize)]
struct AfterTests {
    #[serde(rename="post_test_key")]
    value: String,
}
"##,
    );
    let names: Vec<&str> = items.iter().map(|item| item.name.as_str()).collect();
    assert_eq!(names, vec!["BeforeTests", "LinuxOrTest", "AfterTests"]);
    assert!(items[1].derives("Deserialize"));
    assert!(items[2].derives("Deserialize"));
    assert_eq!(
        items[2].wire_names(true).into_keys().collect::<Vec<_>>(),
        vec!["post_test_key".to_string()]
    );
}

#[test]
#[should_panic(expected = "duplicate serde wire key")]
fn source_parser_rejects_duplicate_wire_keys() {
    let items = parse_items(
        r#"
#[derive(Deserialize)]
struct Duplicate {
    #[serde(rename="same")]
    first: String,
    #[serde(rename = "same")]
    second: String,
}
"#,
    );
    let _ = items[0].wire_names(true);
}
