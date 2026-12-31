use std::fs;
use std::path::{Path, PathBuf};

fn command_js_name(src: &str, func: &str) -> String {
    let Some(at) = src.find(&format!("fn {func}(")) else {
        return func.to_string();
    };
    let preceding = &src[at.saturating_sub(160)..at];
    let Some(attr) = preceding.rfind("#[tauri::command") else {
        return func.to_string();
    };
    let attr_text = &preceding[attr..];
    let Some(rename) = attr_text.find("rename = \"") else {
        return func.to_string();
    };
    let rest = &attr_text[rename + "rename = \"".len()..];
    match rest.find('"') {
        Some(end) => rest[..end].to_string(),
        None => func.to_string(),
    }
}

/// `commands.allow` entry → the permission identifier that grants it.
fn permission_by_command(perm_dir: &Path) -> std::collections::HashMap<String, String> {
    let mut out = std::collections::HashMap::new();
    let Ok(entries) = fs::read_dir(perm_dir) else {
        return out;
    };
    for entry in entries.flatten() {
        let path = entry.path();
        if path.extension().and_then(|e| e.to_str()) != Some("toml") {
            continue;
        }
        let Ok(text) = fs::read_to_string(&path) else {
            continue;
        };
        let mut identifier: Option<String> = None;
        for line in text.lines() {
            let line = line.trim();
            if let Some(rest) = line.strip_prefix("identifier = \"") {
                identifier = rest.strip_suffix('"').map(str::to_string);
            } else if let Some(rest) = line.strip_prefix("commands.allow = [") {
                let Some(id) = identifier.clone() else {
                    continue;
                };
                for name in rest.trim_end_matches(']').split(',') {
                    let name = name.trim().trim_matches('"');
                    if !name.is_empty() {
                        out.insert(name.to_string(), id.clone());
                    }
                }
            }
        }
    }
    out
}

/// Verifies command permissions and the default capability stay aligned.
#[test]
fn every_invoke_command_is_reachable_from_the_default_capability() {
    let root = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let lib_src = fs::read_to_string(root.join("src/lib.rs")).expect("read lib.rs");

    let marker = "tauri::generate_handler![";
    let start = lib_src.find(marker).expect("generate_handler! block") + marker.len();
    let rest = &lib_src[start..];
    // Entries may carry `#[cfg(...)]` attributes, so close on the matching bracket.
    let mut depth = 1usize;
    let end = rest
        .char_indices()
        .find_map(|(at, ch)| {
            match ch {
                '[' => depth += 1,
                ']' => depth -= 1,
                _ => {}
            }
            (depth == 0).then_some(at)
        })
        .expect("generate_handler! close");

    let capabilities =
        fs::read_to_string(root.join("capabilities/default.json")).expect("read default.json");
    let allowed = permission_by_command(&root.join("permissions"));

    let mut unreachable = Vec::new();
    for line in rest[..end].lines() {
        let entry = line.trim().trim_end_matches(',');
        if entry.is_empty() || entry.starts_with("//") || entry.starts_with("#[") {
            continue;
        }
        let (module, func) = match entry.rsplit_once("::") {
            Some((module, func)) => (module, func),
            None => ("lib", entry),
        };
        let module_src = if module == "lib" {
            lib_src.clone()
        } else {
            fs::read_to_string(root.join(format!("src/{}.rs", module.replace("::", "/"))))
                .unwrap_or_else(|_| panic!("read src/{module}.rs for {entry}"))
        };
        let name = command_js_name(&module_src, func);
        match allowed.get(&name) {
            None => unreachable.push(format!("{name}: no permissions/*.toml declares it")),
            Some(id) => {
                if !capabilities.contains(&format!("\"{id}\"")) {
                    unreachable.push(format!(
                        "{name}: permission {id} is missing from capabilities/default.json"
                    ));
                }
            }
        }
    }
    assert!(
        unreachable.is_empty(),
        "commands callable from JS but denied at runtime: {unreachable:#?}"
    );
}

#[test]
fn every_permitted_command_is_registered_in_invoke_handler() {
    let root = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let lib_src = fs::read_to_string(root.join("src/lib.rs")).expect("read lib.rs");

    let marker = "tauri::generate_handler![";
    let start = lib_src.find(marker).expect("generate_handler! block") + marker.len();
    let rest = &lib_src[start..];
    let mut depth = 1usize;
    let end = rest
        .char_indices()
        .find_map(|(at, ch)| {
            match ch {
                '[' => depth += 1,
                ']' => depth -= 1,
                _ => {}
            }
            (depth == 0).then_some(at)
        })
        .expect("generate_handler! close");

    let mut registered = std::collections::BTreeSet::new();
    for line in rest[..end].lines() {
        let entry = line.trim().trim_end_matches(',');
        if entry.is_empty() || entry.starts_with("//") || entry.starts_with("#[") {
            continue;
        }
        let (module, func) = match entry.rsplit_once("::") {
            Some((module, func)) => (module, func),
            None => ("lib", entry),
        };
        let module_src = if module == "lib" {
            lib_src.clone()
        } else {
            fs::read_to_string(root.join(format!("src/{}.rs", module.replace("::", "/"))))
                .unwrap_or_else(|_| panic!("read src/{module}.rs for {entry}"))
        };
        registered.insert(command_js_name(&module_src, func));
    }

    let allowed = permission_by_command(&root.join("permissions"));
    let mut orphans: Vec<String> = allowed
        .iter()
        .filter(|(cmd, _)| !registered.contains(cmd.as_str()))
        .map(|(cmd, id)| format!("{cmd} ({id})"))
        .collect();
    orphans.sort();
    assert!(
        orphans.is_empty(),
        "permissions/*.toml allow unregistered commands: {orphans:#?}"
    );

    let known_ids: std::collections::BTreeSet<&str> =
        allowed.values().map(String::as_str).collect();
    let capabilities: serde_json::Value = serde_json::from_str(
        &fs::read_to_string(root.join("capabilities/default.json")).expect("read default.json"),
    )
    .expect("parse default.json");
    let mut dangling: Vec<String> = capabilities["permissions"]
        .as_array()
        .expect("permissions array")
        .iter()
        .filter_map(|entry| entry.as_str())
        .filter(|id| id.starts_with("allow-") && !known_ids.contains(*id))
        .map(str::to_string)
        .collect();
    dangling.sort();
    assert!(
        dangling.is_empty(),
        "capabilities/default.json references unknown permissions: {dangling:#?}"
    );
}

#[test]
fn badge_permission_is_main_window_only() {
    let root = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let lib_src = fs::read_to_string(root.join("src/lib.rs")).expect("read src/lib.rs");
    assert!(
        lib_src.contains("notifications::den_set_badge_count"),
        "den_set_badge_count must be registered in src/lib.rs generate_handler!"
    );
    let permission = "allow-den-set-badge-count";
    let allowed = permission_by_command(&root.join("permissions"));
    assert_eq!(
        allowed.get("den_set_badge_count").map(String::as_str),
        Some(permission)
    );
    for entry in fs::read_dir(root.join("capabilities")).expect("read capabilities") {
        let path = entry.expect("capability entry").path();
        if path.extension().and_then(|ext| ext.to_str()) != Some("json") {
            continue;
        }
        let raw = fs::read_to_string(&path).expect("read capability");
        let capability: serde_json::Value =
            serde_json::from_str(&raw).expect("parse capability");
        let grants_badge = capability["permissions"]
            .as_array()
            .expect("permissions array")
            .iter()
            .any(|entry| {
                entry.as_str() == Some(permission)
                    || entry["identifier"].as_str() == Some(permission)
            });
        if path.file_name().and_then(|name| name.to_str()) == Some("default.json") {
            assert!(grants_badge);
            assert_eq!(capability["windows"], serde_json::json!(["main"]));
        } else {
            assert!(
                !grants_badge,
                "badge permission escaped main capability: {}",
                path.display()
            );
        }
    }
}

fn extract_item_window_label_prefixes(item_windows_src: &str) -> std::collections::BTreeSet<String> {
    let mut prefixes = std::collections::BTreeSet::new();
    for line in item_windows_src.lines() {
        let trimmed = line.trim();
        let Some(rest) = trimmed.strip_prefix("const ") else {
            continue;
        };
        let Some((name, after_colon)) = rest.split_once(':') else {
            continue;
        };
        if !name.trim().ends_with("_LABEL_PREFIX") {
            continue;
        }
        if let Some((_, quoted)) = after_colon.split_once('"') {
            if let Some((value, _)) = quoted.split_once('"') {
                if !value.is_empty() {
                    prefixes.insert(value.to_string());
                }
            }
        }
    }
    prefixes
}

fn capability_matches_window(pattern: &str, label: &str) -> bool {
    if let Some(prefix) = pattern.strip_suffix('*') {
        label.starts_with(prefix)
    } else {
        pattern == label
    }
}

#[test]
fn durable_close_can_destroy_every_window_it_intercepts() {
    let root = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let item_windows_src = fs::read_to_string(root.join("src/windows/item_windows.rs"))
        .expect("read src/windows/item_windows.rs");
    let prefixes = extract_item_window_label_prefixes(&item_windows_src);
    assert!(
        !prefixes.is_empty(),
        "expected item window label prefixes in src/windows/item_windows.rs"
    );

    let mut concrete_labels = std::collections::BTreeSet::new();
    concrete_labels.insert("main".to_string());
    for prefix in &prefixes {
        concrete_labels.insert(format!("{prefix}sample"));
    }

    let mut capabilities = Vec::new();
    for entry in fs::read_dir(root.join("capabilities")).expect("capabilities dir") {
        let path = entry.expect("capability entry").path();
        if path.extension().and_then(|ext| ext.to_str()) != Some("json") {
            continue;
        }
        let raw = fs::read_to_string(&path).expect("read capability");
        let capability: serde_json::Value =
            serde_json::from_str(&raw).expect("parse capability");
        capabilities.push(capability);
    }
    assert!(!capabilities.is_empty(), "expected at least one window capability");

    let required_permissions = ["core:window:allow-destroy", "core:window:allow-close"];
    for platform in ["linux", "macOS", "windows"] {
        for label in &concrete_labels {
            let mut granted = std::collections::BTreeSet::new();
            for capability in &capabilities {
                let platform_matches = match capability.get("platforms").and_then(|v| v.as_array()) {
                    None => true,
                    Some(platforms) => platforms.iter().any(|p| p.as_str() == Some(platform)),
                };
                if !platform_matches {
                    continue;
                }
                let window_matches = capability["windows"]
                    .as_array()
                    .expect("windows array")
                    .iter()
                    .filter_map(|w| w.as_str())
                    .any(|pattern| capability_matches_window(pattern, label));
                if !window_matches {
                    continue;
                }
                for permission in capability["permissions"]
                    .as_array()
                    .expect("permissions array")
                {
                    if let Some(id) = permission
                        .as_str()
                        .or_else(|| permission["identifier"].as_str())
                    {
                        granted.insert(id.to_string());
                    }
                }
            }
            for needed in required_permissions {
                assert!(
                    granted.contains(needed),
                    "platform {platform} window {label:?} must grant {needed} for durable close"
                );
            }
        }
    }
}

