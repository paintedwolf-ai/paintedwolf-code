//! Holds Den's chat to the invariant WebKit's threaded scrolling makes easy to
//! break: after every native input stream settles, the offset the scrolling
//! thread paints is the offset the main thread hit tests, and both hold the
//! same content extent. When they part, every click lands a fixed distance
//! from the pointer until the next scroll.
//!
//! Drives the real harness Den in a real WKWebView, with notches replayed by
//! the host's own wheel smoothing, and reads WebKit's scrolling tree.
//!
//! Run through `./task den:webkit:scroll`, which serves the harness stack.

use std::time::Duration;

use objc2::MainThreadMarker;
use objc2_foundation::{NSPoint, NSSize};
use serde::Deserialize;

use crate::driver::Driver;

const PAGE: &str = include_str!("scroll_thread_page.js");
/// A person who finished first-run setup and turned tips off, so nothing covers the chat,
/// with level-2 scroll tracing enabled for the harness journal.
const RETURNING_PERSON: &str = r#"try {
  localStorage.setItem("paintedwolf.app-state.v1.onboarding", JSON.stringify({ completedSetupRevision: 2, completedLocalModelStepRevision: 2 }));
  localStorage.setItem("paintedwolf.app-state.v1.firstTimeTips", JSON.stringify({ enabled: false }));
  localStorage.setItem("den:scroll-debug", "2");
} catch {}"#;
const WINDOW: NSSize = NSSize::new(1100.0, 720.0);
/// Notches simulating a long wheel flick.
const FLICK_NOTCHES: usize = 19;
const NOTCH_GAP: Duration = Duration::from_millis(60);
/// Longer than the input settle window, any reclaim, and the glide that returns held range.
const SETTLE: Duration = Duration::from_millis(1600);
const ROUNDS: usize = 6;
/// How far a row above the reader settles from the height it mounted at.
const SETTLE_ABOVE_PX: i32 = 120;
/// When a press lands after a flick's last notch: during its glide, at its landing, and after.
const CLICK_DELAYS_MS: [u64; 6] = [0, 40, 80, 120, 160, 240];
/// A press held past the 150 ms of quiet after which the page lands what waited for a stream.
const PRESS_HOLD: Duration = Duration::from_millis(550);
/// Lines per notch in the long chat, as a mouse with a coarser wheel sends.
const LONG_FLICK_LINES: i32 = 5;
/// How far a selection drag moves down the chat.
const SELECTION_DRAG_PX: f64 = 60.0;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Geometry {
    top: f64,
    height: f64,
    client: f64,
    width: f64,
    left: f64,
    rect_top: f64,
    rect_width: f64,
    rect_height: f64,
}

/// One overflow node of WebKit's scrolling tree.
#[derive(Debug)]
struct ScrollingNode {
    area: (f64, f64),
    content_height: f64,
    position_y: f64,
}

impl ScrollingNode {
    fn unobserved() -> Self {
        Self {
            area: (f64::NAN, f64::NAN),
            content_height: f64::NAN,
            position_y: f64::NAN,
        }
    }
}

pub fn run(url: &str) -> i32 {
    let mtm = MainThreadMarker::new().expect("main thread");
    let den = Driver::open(mtm, WINDOW, Some(RETURNING_PERSON));
    den.load_url(url);
    if let Err(error) = boot(&den) {
        println!("FAIL: harness chat did not load: {error}");
        return 1;
    }
    // The probe found a scrolling thread on this host, so the chat must have a tree.
    if den.scrolling_tree().trim().is_empty() {
        println!("FAIL: WebKit built no scrolling tree for the chat, though the probe found a scrolling thread");
        return 1;
    }
    let mut failures = Vec::new();
    den.eval("__scrollThread.journal(), 0");
    check_in_sync(&den, "seeded chat at the tail", &mut failures);

    match den.eval_async("__scrollThread.updateCollapsedActivity()", Duration::from_secs(15)) {
        Ok(result) if result == "[]" => {}
        Ok(result) => failures.push(format!("collapsed activity updates moved the tail: {result}")),
        Err(error) => failures.push(format!("collapsed activity updates: {error}")),
    }
    check_in_sync(&den, "collapsed activity updates at the tail", &mut failures);

    for round in 0..ROUNDS {
        flick(&den, 8, 1);
        check_in_sync(&den, &format!("steady tail {round}: glide up"), &mut failures);
        flick(&den, FLICK_NOTCHES, -1);
        check_in_sync(&den, &format!("steady tail {round}: glide into the tail"), &mut failures);
    }

    require_js_true(&den, "__scrollThread.flapTail(true)", "arm flapTail", &mut failures);
    let mut saw_remeasure_change = false;
    for round in 0..ROUNDS {
        flick(&den, 8, 1);
        let j1 = check_in_sync(&den, &format!("re-measuring tail {round}: glide up"), &mut failures);
        flick(&den, FLICK_NOTCHES, -1);
        let j2 = check_in_sync(&den, &format!("re-measuring tail {round}: glide into the tail"), &mut failures);
        saw_remeasure_change |= j1.text.contains("range-change") || j2.text.contains("range-change");
    }
    den.eval("__scrollThread.flapTail(false)");
    if !saw_remeasure_change {
        failures.push("re-measuring tail: no scroll range change was observed during movement".into());
    }

    let mut saw_stream_change = false;
    for round in 0..ROUNDS {
        flick(&den, 8, 1);
        check_in_sync(&den, &format!("streaming tail {round}: glide up"), &mut failures);
        // The reply streams in while the glide lands on it and the chat resumes following.
        require_js_true(&den, "__scrollThread.streamTail(1500)", &format!("streaming tail {round}: start"), &mut failures);
        flick(&den, FLICK_NOTCHES, -1);
        let j = check_in_sync(&den, &format!("streaming tail {round}: glide into the tail"), &mut failures);
        saw_stream_change |= j.text.contains("range-change");
    }
    if !saw_stream_change {
        failures.push("streaming tail: no scroll range change was observed during streaming movement".into());
    }

    for (name, delta) in [("shorter", -SETTLE_ABOVE_PX), ("taller", SETTLE_ABOVE_PX)] {
        let mut saw_settle_change = false;
        for round in 0..ROUNDS {
            // Armed at rest, so only the settles under the glide move the reader.
            require_js_true(
                &den,
                &format!("__scrollThread.settleAbove({delta})"),
                &format!("rows above settling {name} {round}: arm"),
                &mut failures,
            );
            check_in_sync(&den, &format!("rows above settling {name} {round}: armed"), &mut failures);
            flick(&den, 12, 1);
            let j = check_in_sync(&den, &format!("rows above settling {name} {round}: glide up"), &mut failures);
            saw_settle_change |= j.text.contains("range-change");
            den.eval("__scrollThread.settleAbove(0)");
            flick(&den, FLICK_NOTCHES, -1);
            check_in_sync(&den, &format!("rows above settling {name} {round}: glide into the tail"), &mut failures);
        }
        if !saw_settle_change {
            failures.push(format!("rows above settling {name}: no scroll range change was observed during movement"));
        }
    }

    // A press stops the host's glide where it is, anywhere in its landing; a held press is
    // still down when the page lands what waited for the stream.
    for (hold, name) in [(Duration::ZERO, "click"), (PRESS_HOLD, "held press")] {
        for (round, after) in CLICK_DELAYS_MS.into_iter().enumerate() {
            // Aimed before the flick, so reading geometry never delays the press.
            let Some(center) = chat_center(&den) else { break };
            flick(&den, 12, 1);
            den.spin(Duration::from_millis(after));
            den.send_click(center, hold);
            check_in_sync(&den, &format!("{name} into a glide {round}: up, {after} ms after the last notch"), &mut failures);
            flick(&den, FLICK_NOTCHES, -1);
            den.spin(Duration::from_millis(after));
            den.send_click(center, hold);
            check_in_sync(&den, &format!("{name} into a glide {round}: into the tail, {after} ms after the last notch"), &mut failures);
        }
    }

    for round in 0..ROUNDS / 2 {
        flick(&den, FLICK_NOTCHES, -1);
        let raw = den.eval_async("__scrollThread.pressNewestDisclosure()", Duration::from_secs(5));
        let pressed = check_disclosure_press(&format!("disclosure at the tail {round}: open"), raw.as_deref().ok(), &mut failures);
        check_in_sync(&den, &format!("disclosure at the tail {round}: open {pressed}"), &mut failures);
        flick(&den, FLICK_NOTCHES, -1);
        let raw = den.eval_async("__scrollThread.pressNewestDisclosure()", Duration::from_secs(5));
        let pressed = check_disclosure_press(&format!("disclosure at the tail {round}: close"), raw.as_deref().ok(), &mut failures);
        check_in_sync(&den, &format!("disclosure at the tail {round}: close {pressed}"), &mut failures);
    }

    close_under_resting_pointer(&den, &mut failures);
    glide_journals(&den, &mut failures);
    clamp_restore_during_live_wheel_stream(&den, &mut failures);

    // A chat long enough that rows unmount far above and mount at their estimates on the way
    // back; flicks of several lines, a selection dragged as the last glide lands.
    match den.eval_async("__scrollThread.extend(36)", Duration::from_secs(900)) {
        Ok(height) => println!("long chat: {height} px"),
        Err(error) => failures.push(format!("long chat did not load: {error}")),
    }
    for (round, after) in CLICK_DELAYS_MS.into_iter().enumerate() {
        let Some(center) = chat_center(&den) else { break };
        flick(&den, 10, LONG_FLICK_LINES);
        den.spin(Duration::from_millis(after));
        den.send_drag(center, SELECTION_DRAG_PX, PRESS_HOLD);
        check_in_sync(&den, &format!("long chat {round}: selection {after} ms after a glide up"), &mut failures);
        for _ in 0..3 {
            flick(&den, 5, -LONG_FLICK_LINES);
            den.spin(Duration::from_millis(300));
        }
        flick(&den, 5, -LONG_FLICK_LINES);
        den.spin(Duration::from_millis(after));
        den.send_drag(center, SELECTION_DRAG_PX, PRESS_HOLD);
        check_in_sync(&den, &format!("long chat {round}: selection {after} ms after flicks into the tail"), &mut failures);
    }

    if failures.is_empty() {
        println!("PASS");
        return 0;
    }
    for failure in &failures {
        println!("FAIL: {failure}");
    }
    1
}

fn boot(den: &Driver) -> Result<(), String> {
    den.spin(Duration::from_secs(2));
    den.eval(PAGE);
    let outcome = match den.eval_async("__scrollThread.seed()", Duration::from_secs(120)) {
        Ok(rows) if rows.parse::<u32>().unwrap_or(0) >= 3 => return Ok(()),
        Ok(rows) => format!("{rows} transcript rows"),
        Err(error) => error,
    };
    let progress = den.eval("String(__scrollThread.progress)").unwrap_or_default();
    let state = den
        .eval("window.__harness ? JSON.stringify(__harness.state()) : 'no harness'")
        .unwrap_or_default();
    Err(format!("{outcome} (last step: {progress}; state: {state})"))
}

fn geometry(den: &Driver) -> Option<Geometry> {
    let json = den.eval("JSON.stringify(__scrollThread.geometry())")?;
    serde_json::from_str(&json).ok()
}

/// Notches over the middle of the chat, spaced like a flick; `lines` is
/// positive to scroll up.
fn flick(den: &Driver, notches: usize, lines: i32) {
    let Some(point) = chat_center(den) else { return };
    for _ in 0..notches {
        den.send_notch(lines, point);
        den.spin(NOTCH_GAP);
    }
}

/// The middle of the chat in the window content view's coordinates, whose origin is its bottom left.
fn chat_center(den: &Driver) -> Option<NSPoint> {
    let g = geometry(den)?;
    Some(NSPoint::new(g.left + g.rect_width / 2.0, WINDOW.height - (g.rect_top + g.rect_height / 2.0)))
}

/// Closes the newest activity section at the tail with a real click while the pointer rests
/// on its header, across nine tail positions 30 px apart.
fn close_under_resting_pointer(den: &Driver, failures: &mut Vec<String>) {
    // Collapse any inner disclosure left open by earlier scenarios so the section header stays in view.
    den.eval("__scrollThread.collapseInnerDisclosures(), 0");
    den.spin(SETTLE);
    for pad in (0..=240).step_by(30) {
        den.eval(&format!("__scrollThread.padTail({pad}), 0"));
        flick(den, FLICK_NOTCHES, -1);
        den.spin(SETTLE);
        den.eval("__scrollThread.pressSection(false)");
        den.spin(SETTLE);
        flick(den, FLICK_NOTCHES, -1);
        den.spin(SETTLE);
        // Drain setup entries so the close journal starts cleanly.
        den.eval("__scrollThread.journal(), 0");
        let point = den
            .eval("JSON.stringify(__scrollThread.sectionPoint())")
            .and_then(|json| serde_json::from_str::<serde_json::Value>(&json).ok());
        let Some(point) = point.filter(|p| p["open"] == true) else {
            failures.push(format!("close under a resting pointer pad={pad}: newest section not open"));
            continue;
        };
        let x = point["x"].as_f64().unwrap_or(0.0);
        let y = point["y"].as_f64().unwrap_or(0.0);
        let hit = point["hit"].as_str().unwrap_or("none");
        let at = NSPoint::new(x, WINDOW.height - y);
        den.send_move(at);
        den.spin(Duration::from_millis(80));
        let hovered = den.eval("__scrollThread.hovered()").unwrap_or_default();
        if hovered.is_empty() || hovered == "none" {
            failures.push(format!(
                "close under a resting pointer pad={pad}: page reported no hovered element before press (at {x:.0},{y:.0} hit={hit})"
            ));
        }
        den.eval(&format!("__scrollThread.log('resting-pointer click at {x:.0} {y:.0} hit={hit} hover={hovered}'), 0"));
        den.send_click(at, Duration::from_millis(60));
        let journal = check_in_sync(den, &format!("close under a resting pointer pad={pad}"), failures);
        let still_open = den.eval("JSON.stringify(__scrollThread.sectionPoint()?.open)");
        check_section_closed(
            &format!("close under a resting pointer pad={pad}"),
            still_open.as_deref(),
            x,
            y,
            &hovered,
            failures,
        );
        println!(
            "  resting-pointer journal pad={pad}:\n    {}",
            journal.text.replace('\n', "\n    ")
        );
    }
    den.eval("__scrollThread.padTail(0), 0");
}

/// Prints level-2 journals for one undeclared-contraction glide and one input-settle glide.
fn glide_journals(den: &Driver, failures: &mut Vec<String>) {
    // 1. Undeclared-contraction glide: unpin above the tail, let input settle, then contract.
    den.eval("__scrollThread.setTailBlock(240), 0");
    flick(den, FLICK_NOTCHES, -1);
    den.spin(SETTLE);
    flick(den, 1, 1);
    den.spin(SETTLE);
    den.eval("__scrollThread.journal(), 0");
    den.eval("__scrollThread.setTailBlock(0), 0");
    let journal = check_in_sync(den, "undeclared-contraction glide", failures);
    println!(
        "  undeclared-contraction glide journal:\n    {}",
        journal.text.replace('\n', "\n    ")
    );
    check_glide_journal("undeclared-contraction glide", &journal.records, failures);

    // 2. Input-settle glide: wheel up so follow ends while direct input stays active, then contract.
    den.eval("__scrollThread.setTailBlock(240), 0");
    flick(den, FLICK_NOTCHES, -1);
    den.spin(SETTLE);
    flick(den, 1, 1);
    // Let the 200 ms wheel glide finish unfollowing while staying inside the 600 ms input window.
    den.spin(Duration::from_millis(250));
    den.eval("__scrollThread.journal(), 0");
    den.eval("__scrollThread.setTailBlock(0), 0");
    let journal = check_in_sync(den, "input-settle glide", failures);
    println!(
        "  input-settle glide journal:\n    {}",
        journal.text.replace('\n', "\n    ")
    );
    check_glide_journal("input-settle glide", &journal.records, failures);

    // Restore tail following so subsequent scenarios start pinned to the newest row.
    flick(den, FLICK_NOTCHES, -1);
    den.spin(SETTLE);
}

#[derive(Default, serde::Deserialize)]
struct ScrollJournal {
    #[serde(default)]
    text: String,
    #[serde(default)]
    records: Vec<JournalRecord>,
}

#[derive(serde::Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
enum JournalRecord {
    ExtentHold {
        #[allow(dead_code)]
        ms: u64,
        from: f64,
        to: f64,
    },
    Wheel {
        ms: u64,
        #[allow(dead_code)]
        dy: f64,
    },
    Commit {
        ms: u64,
        source: String,
        #[serde(default)]
        text: String,
    },
}

fn check_glide_journal(label: &str, records: &[JournalRecord], failures: &mut Vec<String>) {
    let holds: Vec<(f64, f64)> = records
        .iter()
        .filter_map(|record| match record {
            JournalRecord::ExtentHold { from, to, .. } => Some((*from, *to)),
            _ => None,
        })
        .collect();
    if holds.is_empty() {
        failures.push(format!("{label}: expected extent-hold records in journal"));
        return;
    }
    let releases = holds.iter().filter(|(_, to)| *to == 0.0).count();
    let resizes = holds
        .iter()
        .filter(|(from, to)| *from != 0.0 && *to != 0.0)
        .count();
    if releases != 1 || resizes != 0 {
        failures.push(format!(
            "{label}: expected 1 release and 0 mid-glide resizes, got {releases} releases and {resizes} resizes"
        ));
    }
}

/// Contracts content at the end while a wheel stream holds range, then verifies a real click
/// lands on the element under the pointer and the journal shows only the clamp restore during the stream.
fn clamp_restore_during_live_wheel_stream(den: &Driver, failures: &mut Vec<String>) {
    den.eval("__scrollThread.collapseInnerDisclosures(), 0");
    den.spin(SETTLE);
    den.eval("__scrollThread.setTailBlock(240), 0");
    flick(den, FLICK_NOTCHES, -1);
    den.spin(SETTLE);
    den.eval("__scrollThread.journal(), 0");

    // One upward notch unfollows and starts a live wheel stream with range held; contract under it.
    flick(den, 1, 1);
    den.eval("__scrollThread.setTailBlock(0), 0");

    let journal = check_in_sync(den, "clamp restore during live wheel stream", failures);
    println!(
        "  clamp-restore live-stream journal:\n    {}",
        journal.text.replace('\n', "\n    ")
    );
    check_live_stream_restore_journal(
        "clamp restore during live wheel stream",
        &journal.records,
        failures,
    );

    // Click the newest activity section header and verify hit testing lands on it.
    let point = den
        .eval("JSON.stringify(__scrollThread.sectionPoint())")
        .and_then(|json| serde_json::from_str::<serde_json::Value>(&json).ok());
    if let Some(point) = point.filter(|p| p["inView"] == true) {
        let x = point["x"].as_f64().unwrap_or(0.0);
        let y = point["y"].as_f64().unwrap_or(0.0);
        let open_before = point["open"].as_bool().unwrap_or(false);
        let at = NSPoint::new(x, WINDOW.height - y);
        den.send_move(at);
        den.spin(Duration::from_millis(80));
        let hovered = den.eval("__scrollThread.hovered()").unwrap_or_default();
        if hovered.is_empty() || hovered == "none" {
            failures.push(format!(
                "clamp restore during live wheel stream: no hovered element before click at ({x:.0},{y:.0})"
            ));
        }
        den.send_click(at, Duration::from_millis(60));
        check_in_sync(den, "clamp restore during live wheel stream: post-click", failures);
        let open_after = den
            .eval("JSON.stringify(__scrollThread.sectionPoint()?.open)")
            .unwrap_or_default();
        let toggled = open_after.contains(if open_before { "false" } else { "true" });
        if !toggled {
            failures.push(format!(
                "clamp restore during live wheel stream: click at ({x:.0},{y:.0}) did not toggle section (open_before={open_before}, open_after={open_after}, hover={hovered})"
            ));
        }
    } else {
        failures.push(
            "clamp restore during live wheel stream: newest section header not in view for click check".into(),
        );
    }

    // Restore tail following so subsequent scenarios start pinned to the newest row.
    flick(den, FLICK_NOTCHES, -1);
    den.spin(SETTLE);
}

fn check_live_stream_restore_journal(
    label: &str,
    records: &[JournalRecord],
    failures: &mut Vec<String>,
) {
    let last_wheel_ms = records
        .iter()
        .filter_map(|record| match record {
            JournalRecord::Wheel { ms, .. } => Some(*ms),
            _ => None,
        })
        .max();
    let Some(wheel_ms) = last_wheel_ms else {
        failures.push(format!("{label}: expected wheel event in journal"));
        return;
    };
    let mut restores = 0usize;
    let mut other_writes = Vec::new();
    for record in records {
        let JournalRecord::Commit { ms, source, text } = record else {
            continue;
        };
        if *ms > wheel_ms + 150 {
            continue;
        }
        if source == "layout_compensation" {
            restores += 1;
        } else {
            other_writes.push(text.as_str());
        }
    }
    if restores == 0 {
        failures.push(format!("{label}: expected layout_compensation restore in journal"));
    }
    if !other_writes.is_empty() {
        failures.push(format!(
            "{label}: unexpected commit during live wheel stream: {}",
            other_writes.join("; ")
        ));
    }
}

fn check_in_sync(den: &Driver, label: &str, failures: &mut Vec<String>) -> ScrollJournal {
    den.spin(SETTLE);
    let Some(g) = geometry(den) else {
        failures.push(format!("{label}: chat geometry unreadable"));
        return ScrollJournal::default();
    };
    let tree = den.scrolling_tree();
    let journal = den
        .eval("JSON.stringify(__scrollThread.journalData())")
        .and_then(|json| serde_json::from_str::<ScrollJournal>(&json).ok())
        .unwrap_or_default();
    let failed_before = failures.len();
    let Some(node) = chat_node(&tree, &g) else {
        failures.push(format!("{label}: no scrolling node for the chat ({}x{})\n{tree}", g.width, g.client));
        return journal;
    };
    println!(
        "{label}: scrolling thread at {:.0} of {:.0}, main thread at {:.0} of {:.0}",
        node.position_y, node.content_height, g.top, g.height
    );
    check_node_sync(label, &node, &g, failures);
    if failures.len() > failed_before {
        println!(
            "  main thread since the previous check:\n    {}",
            journal.text.replace('\n', "\n    ")
        );
    }
    journal
}

fn require_js_true(den: &Driver, expr: &str, label: &str, failures: &mut Vec<String>) {
    let got = den.eval(&format!("JSON.stringify({expr})"));
    if got.as_deref().map(str::trim) != Some("true") {
        failures.push(format!("{label}: {expr} returned {got:?}, expected true"));
    }
}

#[derive(Deserialize)]
struct DisclosurePressResult {
    pressed: bool,
    #[serde(default)]
    label: String,
    changed: bool,
    #[serde(default)]
    before: Option<String>,
    #[serde(default)]
    after: Option<String>,
}

fn check_disclosure_press(label: &str, raw: Option<&str>, failures: &mut Vec<String>) -> String {
    let Some(raw) = raw else {
        failures.push(format!("{label}: disclosure press returned no result"));
        return "none".into();
    };
    let Ok(result) = serde_json::from_str::<DisclosurePressResult>(raw) else {
        failures.push(format!("{label}: disclosure press returned unreadable result {raw:?}"));
        return "none".into();
    };
    if !result.pressed || !result.changed {
        failures.push(format!(
            "{label}: disclosure press did not change state (pressed={}, changed={}, before={:?}, after={:?}, label={:?})",
            result.pressed, result.changed, result.before, result.after, result.label
        ));
    }
    result.label
}

fn check_section_closed(
    label: &str,
    raw: Option<&str>,
    x: f64,
    y: f64,
    hovered: &str,
    failures: &mut Vec<String>,
) {
    if raw.map(str::trim) != Some("false") {
        failures.push(format!(
            "{label}: real click at ({x:.0},{y:.0}) did not observe closed section (open={raw:?}, hover={hovered})"
        ));
    }
}

fn check_node_sync(label: &str, node: &ScrollingNode, g: &Geometry, failures: &mut Vec<String>) {
    if !node.position_y.is_finite() || !g.top.is_finite() {
        failures.push(format!(
            "{label}: non-finite scroll offset (scrolling thread {}, main thread {})",
            node.position_y, g.top
        ));
    } else if (node.position_y - g.top).abs() > 1.0 {
        failures.push(format!(
            "{label}: painted at offset {:.0} but hit testing at {:.0}; clicks land {:.0}px from the pointer",
            node.position_y,
            g.top,
            node.position_y - g.top
        ));
    }
    if !node.content_height.is_finite() || !g.height.is_finite() {
        failures.push(format!(
            "{label}: non-finite content extent (scrolling thread {}, main thread {})",
            node.content_height, g.height
        ));
    } else if (node.content_height - g.height).abs() > 1.0 {
        failures.push(format!(
            "{label}: scrolling thread holds extent {:.0}, main thread {:.0}",
            node.content_height, g.height
        ));
    }
}

/// The overflow node whose scrollable area is the chat viewport.
fn chat_node(tree: &str, g: &Geometry) -> Option<ScrollingNode> {
    parse_overflow_nodes(tree)
        .into_iter()
        .filter(|node| (node.area.0 - g.width).abs() <= 1.0 && (node.area.1 - g.client).abs() <= 1.0)
        .min_by(|a, b| {
            let da = (a.content_height - g.height).abs();
            let db = (b.content_height - g.height).abs();
            da.total_cmp(&db)
        })
}

fn parse_overflow_nodes(tree: &str) -> Vec<ScrollingNode> {
    let mut nodes = Vec::new();
    let mut current: Option<ScrollingNode> = None;
    for line in tree.lines().map(str::trim) {
        if line.starts_with("(overflow scrolling node") {
            nodes.extend(current.take());
            current = Some(ScrollingNode::unobserved());
            continue;
        }
        let Some(node) = current.as_mut() else { continue };
        if let Some(rest) = line.strip_prefix("(scrollable area size ") {
            node.area = size(rest);
        } else if let Some(rest) = line.strip_prefix("(total content size ") {
            node.content_height = size(rest).1;
        } else if let Some(rest) = line.strip_prefix("(scroll position (") {
            node.position_y = rest
                .split(',')
                .nth(1)
                .and_then(|y| y.trim_end_matches(')').trim().parse().ok())
                .unwrap_or(f64::NAN);
        }
    }
    nodes.extend(current);
    nodes
}

/// Reads `width=W height=H)`.
fn size(text: &str) -> (f64, f64) {
    let field = |name: &str| {
        text.split_whitespace()
            .find_map(|part| part.strip_prefix(name))
            .and_then(|value| value.trim_end_matches(')').parse().ok())
            .unwrap_or(f64::NAN)
    };
    (field("width="), field("height="))
}

#[cfg(test)]
mod tests {
    use super::*;

    const TREE: &str = "(scrolling tree
  (frame scrolling node
(scrollable area size width=1100 height=720)
(total content size width=1100 height=720)
(overflow scrolling node
  (scrollable area size width=786 height=600)
  (total content size width=786 height=2387)
  (last committed scroll position (0,1787))
  (scroll position (0,1832)))
(overflow scrolling node
  (scrollable area size width=240 height=600)
  (total content size width=240 height=900)
  (scroll position (0,0)))))";

    #[test]
    fn reads_each_overflow_node() {
        let nodes = parse_overflow_nodes(TREE);
        assert_eq!(nodes.len(), 2);
        assert_eq!(nodes[0].area, (786.0, 600.0));
        assert_eq!(nodes[0].content_height, 2387.0);
        assert_eq!(nodes[0].position_y, 1832.0);
    }

    #[test]
    fn picks_the_chat_by_its_viewport() {
        let g = Geometry {
            top: 1787.0,
            height: 2387.0,
            client: 600.0,
            width: 786.0,
            left: 304.0,
            rect_top: 36.0,
            rect_width: 786.0,
            rect_height: 599.5,
        };
        let node = chat_node(TREE, &g).expect("chat node");
        assert_eq!(node.position_y, 1832.0);
    }

    #[test]
    fn check_node_sync_rejects_non_finite_or_missing_geometry() {
        let g = Geometry {
            top: 1832.0,
            height: 2387.0,
            client: 600.0,
            width: 786.0,
            left: 0.0,
            rect_top: 0.0,
            rect_width: 786.0,
            rect_height: 600.0,
        };
        let bad_tree = "(scrolling tree
  (overflow scrolling node
    (scrollable area size width=786 height=600)
    (total content size width=786 height=bad)
    (scroll position (0,bad))))";
        let node = chat_node(bad_tree, &g).expect("area matches");
        let mut failures = Vec::new();
        check_node_sync("bad geometry", &node, &g, &mut failures);
        assert_eq!(failures.len(), 2, "expected offset and extent failures: {failures:?}");

        let missing_tree = "(scrolling tree
  (overflow scrolling node
    (scrollable area size width=786 height=600)))";
        let missing = chat_node(missing_tree, &g).expect("area matches");
        let mut missing_failures = Vec::new();
        check_node_sync("missing fields", &missing, &g, &mut missing_failures);
        assert_eq!(missing_failures.len(), 2, "omitted offset/extent must fail: {missing_failures:?}");

        let valid = chat_node(TREE, &g).expect("valid node");
        let mut valid_failures = Vec::new();
        check_node_sync("valid", &valid, &g, &mut valid_failures);
        assert!(valid_failures.is_empty(), "valid matching node must pass: {valid_failures:?}");
    }

    #[test]
    fn disclosure_and_section_checks_require_observed_state_change() {
        let mut failures = Vec::new();
        check_disclosure_press("missing", None, &mut failures);
        check_disclosure_press("none", Some(r#"{"pressed":false,"label":"none","changed":false}"#), &mut failures);
        check_disclosure_press("unchanged", Some(r#"{"pressed":true,"label":"Tools","changed":false,"before":"false","after":"false"}"#), &mut failures);
        assert_eq!(failures.len(), 3, "unobserved disclosure presses must fail: {failures:?}");

        let mut ok_failures = Vec::new();
        let label = check_disclosure_press("toggled", Some(r#"{"pressed":true,"label":"Tools","changed":true,"before":"false","after":"true"}"#), &mut ok_failures);
        assert_eq!(label, "Tools");
        assert!(ok_failures.is_empty(), "changed disclosure must pass: {ok_failures:?}");

        let mut close_failures = Vec::new();
        for raw in [None, Some(""), Some("undefined"), Some("null"), Some("true")] {
            check_section_closed("close", raw, 10.0, 20.0, "button", &mut close_failures);
        }
        assert_eq!(close_failures.len(), 5, "non-false open states must fail: {close_failures:?}");

        let mut closed_ok = Vec::new();
        check_section_closed("close", Some("false"), 10.0, 20.0, "button", &mut closed_ok);
        assert!(closed_ok.is_empty(), "explicit false must pass: {closed_ok:?}");
    }
}
