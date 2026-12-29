//! TB02 / D12 macOS native Den owned-window WKWebView probe.
//!
//! Opens a real owned `NSWindow` + ephemeral `WKWebView` pointed at the live harness Den URL,
//! connects via `window.__harness`, focuses a known landmark, dispatches a real native `Tab`
//! `NSEvent` through `NSApplication::sendEvent:`, verifies the DOM focus transition and live
//! API readback, captures a native PNG screenshot of the owned `WKWebView`, and prints a
//! single structured JSON receipt to stdout.

use std::path::Path;
use std::time::Duration;

use objc2::MainThreadMarker;
use objc2_foundation::NSSize;
use serde_json::{json, Value};

use crate::driver::Driver;

const RETURNING_PERSON: &str = r#"try {
  localStorage.setItem("paintedwolf.app-state.v1.onboarding", JSON.stringify({ completedSetupRevision: 2, completedLocalModelStepRevision: 2 }));
  localStorage.setItem("paintedwolf.app-state.v1.firstTimeTips", JSON.stringify({ enabled: false }));
} catch {}"#;

const WINDOW: NSSize = NSSize::new(1280.0, 800.0);

const SETUP_EXPR: &str = r#"(async () => {
  for (let i = 0; i < 240 && !window.__harness; i++) {
    await new Promise((r) => setTimeout(r, 250));
  }
  if (!window.__harness) {
    return { ok: false, error: "harness API missing" };
  }
  for (let i = 0; i < 480 && !(__harness.state().connected && __harness.state().view !== "loading"); i++) {
    await new Promise((r) => setTimeout(r, 250));
  }
  const st = __harness.state();
  if (!st.connected) {
    return { ok: false, error: "harness not connected", state: st };
  }
  const opened = await __harness.openProject("Harness");
  if (opened?.ok !== true) {
    return { ok: false, error: "openProject failed", detail: opened };
  }
  const session = await __harness.newSession();
  if (session?.ok !== true) {
    return { ok: false, error: "newSession failed", detail: session };
  }
  await new Promise((r) => setTimeout(r, 500));
  const composer = document.querySelector("textarea, [contenteditable='true'], input[type='text']");
  if (composer && typeof composer.focus === "function") {
    composer.focus();
  }
  await new Promise((r) => setTimeout(r, 150));
  return {
    ok: true,
    state: __harness.state(),
    sessionId: session.sessionId || __harness.state().sessionId || "",
  };
})()"#;

const FOCUS_BEFORE_EXPR: &str = r#"(async () => {
  const el = document.activeElement;
  window.__weaProbeFocusBefore = el;
  const tagName = el ? (el.tagName || "") : "";
  const testId = el && el.getAttribute ? (el.getAttribute("data-testid") || "") : "";
  const role = el && el.getAttribute ? (el.getAttribute("role") || "") : "";
  const ariaLabel = el && el.getAttribute ? (el.getAttribute("aria-label") || "") : "";
  return {
    tagName,
    testId,
    role,
    ariaLabel,
    hasElement: Boolean(el),
    key: `${tagName}|${testId}|${role}|${ariaLabel}`,
  };
})()"#;

const FOCUS_AFTER_EXPR: &str = r#"(async () => {
  const el = document.activeElement;
  const before = window.__weaProbeFocusBefore;
  const tagName = el ? (el.tagName || "") : "";
  const testId = el && el.getAttribute ? (el.getAttribute("data-testid") || "") : "";
  const role = el && el.getAttribute ? (el.getAttribute("role") || "") : "";
  const ariaLabel = el && el.getAttribute ? (el.getAttribute("aria-label") || "") : "";
  return {
    tagName,
    testId,
    role,
    ariaLabel,
    hasElement: Boolean(el),
    hadBefore: Boolean(before),
    elementChanged: Boolean(el && before && el !== before),
    key: `${tagName}|${testId}|${role}|${ariaLabel}`,
  };
})()"#;

const FOCUS_CLEANUP_EXPR: &str = "(delete window.__weaProbeFocusBefore, true)";

const MUTATE_ACTIVE_LABEL_EXPR: &str = r#"(async () => {
  const el = document.activeElement;
  if (!el || !el.setAttribute) {
    return false;
  }
  const prev = el.getAttribute("aria-label") || "";
  el.setAttribute("aria-label", `${prev} [probe-label-changed]`);
  return true;
})()"#;

fn focus_moved(focus_after: &Value) -> bool {
    focus_after
        .get("elementChanged")
        .and_then(Value::as_bool)
        .unwrap_or(false)
}

fn state_after_matches_session(setup_val: &Value, state_after: &Value) -> bool {
    let expected_session = setup_val
        .get("sessionId")
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim();
    if expected_session.is_empty() {
        return false;
    }
    let connected = state_after
        .get("connected")
        .and_then(Value::as_bool)
        .unwrap_or(false);
    let actual_session = state_after
        .get("sessionId")
        .and_then(Value::as_str)
        .unwrap_or("")
        .trim();
    connected && actual_session == expected_session
}

fn probe_passed(
    setup_val: &Value,
    focus_after: &Value,
    state_after: &Value,
    screenshot_bytes: usize,
) -> bool {
    focus_moved(focus_after)
        && state_after_matches_session(setup_val, state_after)
        && screenshot_bytes > 0
}

pub fn run(url: &str, screenshot_path: &str) -> i32 {
    run_with_mode(url, screenshot_path, false)
}

pub fn run_same_element_label_control(url: &str, screenshot_path: &str) -> i32 {
    run_with_mode(url, screenshot_path, true)
}

fn run_with_mode(url: &str, screenshot_path: &str, same_element_label_control: bool) -> i32 {
    let mtm = MainThreadMarker::new().expect("wea-native-probe runs on the main thread");
    let driver = Driver::open(mtm, WINDOW, Some(RETURNING_PERSON));
    let owned_window_number = driver.window.windowNumber();
    let pid = std::process::id();

    driver.load_url(url);
    driver.spin(Duration::from_millis(800));

    let setup_raw = match driver.eval_async(SETUP_EXPR, Duration::from_secs(90)) {
        Ok(raw) => raw,
        Err(err) => {
            let receipt = json!({
                "schema": "wea-native-den-macos-wkwebview-v1",
                "tier": "native-den-wkwebview",
                "owned_window_number": owned_window_number,
                "pid": pid,
                "passed": false,
                "error": format!("setup failed: {err}"),
            });
            println!("{receipt}");
            return 1;
        }
    };
    let setup_val: Value = serde_json::from_str(&setup_raw).unwrap_or_else(|_| json!({"ok": false}));
    if setup_val.get("ok").and_then(Value::as_bool) != Some(true) {
        let receipt = json!({
            "schema": "wea-native-den-macos-wkwebview-v1",
            "tier": "native-den-wkwebview",
            "owned_window_number": owned_window_number,
            "pid": pid,
            "passed": false,
            "setup": setup_val,
            "error": "harness setup returned ok != true",
        });
        println!("{receipt}");
        return 1;
    }

    let focus_before_raw = driver
        .eval_async(FOCUS_BEFORE_EXPR, Duration::from_secs(5))
        .unwrap_or_else(|_| "{}".into());
    let focus_before: Value = serde_json::from_str(&focus_before_raw).unwrap_or_else(|_| json!({}));

    let focus_after = if same_element_label_control {
        // Control: keep focus on the same DOM element and mutate only its aria-label.
        let _ = driver.eval_async(MUTATE_ACTIVE_LABEL_EXPR, Duration::from_secs(5));
        driver.spin(Duration::from_millis(150));
        let focus_after_raw = driver
            .eval_async(FOCUS_AFTER_EXPR, Duration::from_secs(5))
            .unwrap_or_else(|_| "{}".into());
        serde_json::from_str(&focus_after_raw).unwrap_or_else(|_| json!({}))
    } else {
        // Dispatch a real native Tab NSEvent (macOS virtual keyCode 48) through NSApplication::sendEvent:.
        driver.send_key(48, "\t");
        driver.spin(Duration::from_millis(300));

        let mut focus_after_raw = driver
            .eval_async(FOCUS_AFTER_EXPR, Duration::from_secs(5))
            .unwrap_or_else(|_| "{}".into());
        let mut focus_after: Value =
            serde_json::from_str(&focus_after_raw).unwrap_or_else(|_| json!({}));

        if !focus_moved(&focus_after) {
            driver.send_key(48, "\t");
            driver.spin(Duration::from_millis(300));
            focus_after_raw = driver
                .eval_async(FOCUS_AFTER_EXPR, Duration::from_secs(5))
                .unwrap_or_else(|_| "{}".into());
            focus_after = serde_json::from_str(&focus_after_raw).unwrap_or_else(|_| json!({}));
        }
        focus_after
    };
    let _ = driver.eval_async(FOCUS_CLEANUP_EXPR, Duration::from_secs(2));

    let focus_changed = focus_moved(&focus_after);

    let state_after_raw = driver
        .eval_async("window.__harness ? window.__harness.state() : null", Duration::from_secs(5))
        .unwrap_or_else(|_| "null".into());
    let state_after: Value = serde_json::from_str(&state_after_raw).unwrap_or(Value::Null);

    let png_path = Path::new(screenshot_path);
    let (screenshot_bytes, screenshot_error) = match driver.capture_png(png_path) {
        Ok(n) => (n, Value::Null),
        Err(err) => (0, Value::String(err)),
    };

    let passed = probe_passed(&setup_val, &focus_after, &state_after, screenshot_bytes);
    let receipt = json!({
        "schema": "wea-native-den-macos-wkwebview-v1",
        "tier": "native-den-wkwebview",
        "owned_window_number": owned_window_number,
        "pid": pid,
        "session_id": setup_val.get("sessionId").cloned().unwrap_or(Value::String(String::new())),
        "focus_before": focus_before,
        "focus_after": focus_after,
        "focus_changed": focus_changed,
        "api_readback": state_after,
        "screenshot_path": screenshot_path,
        "screenshot_bytes": screenshot_bytes,
        "screenshot_error": screenshot_error,
        "passed": passed,
    });
    println!("{receipt}");
    if passed { 0 } else { 1 }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn passes_when_element_moves_and_session_stays_connected() {
        let setup = json!({ "ok": true, "sessionId": "sess-1" });
        let focus_after = json!({
            "tagName": "BUTTON",
            "elementChanged": true,
            "key": "BUTTON|send|button|Send",
        });
        let state_after = json!({ "connected": true, "sessionId": "sess-1" });
        assert!(probe_passed(&setup, &focus_after, &state_after, 1024));
    }

    #[test]
    fn rejects_same_element_even_when_aria_label_changes() {
        let setup = json!({ "ok": true, "sessionId": "sess-1" });
        let focus_after = json!({
            "tagName": "TEXTAREA",
            "ariaLabel": "Updated label",
            "elementChanged": false,
            "key": "TEXTAREA|composer||Updated label",
        });
        let state_after = json!({ "connected": true, "sessionId": "sess-1" });
        assert!(!probe_passed(&setup, &focus_after, &state_after, 1024));
    }

    #[test]
    fn rejects_disconnected_missing_or_mismatched_state_after() {
        let setup = json!({ "ok": true, "sessionId": "sess-1" });
        let focus_after = json!({ "elementChanged": true });
        assert!(!probe_passed(&setup, &focus_after, &Value::Null, 1024));
        assert!(!probe_passed(
            &setup,
            &focus_after,
            &json!({ "connected": false, "sessionId": "sess-1" }),
            1024,
        ));
        assert!(!probe_passed(
            &setup,
            &focus_after,
            &json!({ "connected": true, "sessionId": "sess-2" }),
            1024,
        ));
        assert!(!probe_passed(
            &json!({ "ok": true, "sessionId": "" }),
            &focus_after,
            &json!({ "connected": true, "sessionId": "" }),
            1024,
        ));
    }
}
