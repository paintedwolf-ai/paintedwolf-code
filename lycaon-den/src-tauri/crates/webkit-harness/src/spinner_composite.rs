//! The composer spinner keeps its composited rotation through a parked command.
//!
//! Drives the harness Den with a manual model: one `command` call that runs
//! inline for the full inline wait and then parks, while the label changes, the
//! composer grows and shrinks, transcript disclosures above it open and close,
//! and the window resizes. On every sample where the spinner's CSS animation
//! runs and the spinner is visible, the shared reader must find the rotation at
//! its rect advanced since the previous sample (or first seen after a gap).
//! This is the manual qualification of that reader against real WebKit, so it
//! needs a Mac with its console unlocked and fails at once on a hidden page.

use std::collections::BTreeMap;
use std::time::{Duration, Instant};

use composite_layers::{rotation_at, PageRect, SpinnerRotation};
use objc2::MainThreadMarker;
use objc2_foundation::NSSize;
use serde::{Deserialize, Serialize};

use crate::command_receipt_smoke::RETURNING_PERSON;
use crate::driver::Driver;

const PAGE: &str = include_str!("spinner_composite_page.js");
const WINDOW: NSSize = NSSize::new(1100.0, 720.0);
const GROWN: NSSize = NSSize::new(1280.0, 820.0);
/// Thirty seconds inline (the inline wait), then a park of the rest.
const SLEEP_SECONDS: u32 = 75;
/// The interval between layer reads; not a multiple of the spinner's 0.75 s
/// turn, so each read presents a new angle.
const SAMPLE: Duration = Duration::from_millis(250);
/// Covers WebKit's layer tree commit after a layout.
const COMMIT: Duration = Duration::from_millis(40);
/// Samples once the turn has resumed after the command, so the spinner's exit is seen.
const SETTLE_SAMPLES: usize = 40;
/// WebKit composites no animation for a hidden page, so the run cannot qualify the reader.
const HIDDEN: &str = "the page is hidden; run with the window on screen and the console unlocked";
const MAX_SAMPLES: usize = (SLEEP_SECONDS as usize + 90) * 4;
/// Checked samples the command's run must cover, inline and parked.
const REQUIRED_CHECKED: usize = (SLEEP_SECONDS as usize - 5) * 4;

#[derive(Deserialize)]
struct Sample {
    present: bool,
    woke: bool,
    hidden: bool,
    element: Option<u32>,
    rect: Option<PageRect>,
    running: Option<bool>,
    visible: Option<bool>,
    centre: Option<String>,
    label: Option<String>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Failure {
    sample: usize,
    element: u32,
    rect: PageRect,
    previous: Option<f64>,
    rotation: SpinnerRotation,
}

#[derive(Default, Serialize)]
#[serde(rename_all = "camelCase")]
struct Evidence {
    samples: usize,
    checked: usize,
    /// Samples whose spinner moved within the commit wait, so the layer tree may lag the page.
    moving: usize,
    required_checked: usize,
    elements: u32,
    labels: BTreeMap<String, usize>,
    rotations: BTreeMap<&'static str, usize>,
    actions: Vec<(usize, &'static str)>,
    woke: bool,
    failures: usize,
    first_failures: Vec<Failure>,
}

/// One action between samples, keyed by sample index.
fn action_at(sample: usize) -> Option<&'static str> {
    // Inline: 0–120 samples. Parked: 120 onward.
    match sample {
        40 => Some("composer-grow"),
        60 => Some("composer-shrink"),
        80 => Some("transcript-toggle"),
        150 => Some("composer-grow"),
        170 => Some("window-grow"),
        190 => Some("transcript-toggle"),
        210 => Some("window-shrink"),
        230 => Some("composer-shrink"),
        _ => None,
    }
}

fn perform(den: &Driver, action: &str) {
    match action {
        "composer-grow" => {
            den.eval("window.__spinnerComposite.fillComposer('one\\ntwo\\nthree\\nfour\\nfive')");
        }
        "composer-shrink" => {
            den.eval("window.__spinnerComposite.fillComposer('')");
        }
        "transcript-toggle" => {
            den.eval("window.__spinnerComposite.toggleTranscript()");
        }
        "window-grow" => den.window.setContentSize(GROWN),
        "window-shrink" => den.window.setContentSize(WINDOW),
        _ => unreachable!("unknown action {action}"),
    }
}

fn kind(rotation: &SpinnerRotation) -> &'static str {
    match rotation {
        SpinnerRotation::Advanced { .. } => "advanced",
        SpinnerRotation::First { .. } => "first",
        SpinnerRotation::Frozen { .. } => "frozen",
        SpinnerRotation::Missing { .. } => "missing",
        SpinnerRotation::OutOfProcess => "outOfProcess",
        SpinnerRotation::Unsupported => "unsupported",
    }
}

pub fn run(url: &str) -> i32 {
    let mtm = MainThreadMarker::new().expect("main thread");
    let den = Driver::open(mtm, WINDOW, Some(RETURNING_PERSON));
    den.load_url(url);
    let mut ready = false;
    for _ in 0..240 {
        if den.eval("window.__harness ? 'ready' : ''").as_deref() == Some("ready") {
            ready = true;
            break;
        }
        den.spin(SAMPLE);
    }
    if !ready {
        eprintln!("FAIL: window.__harness did not appear");
        return 1;
    }
    den.eval(PAGE);
    if den.eval("document.visibilityState").as_deref() != Some("visible") {
        eprintln!("FAIL: {HIDDEN}");
        return 1;
    }
    if let Err(err) = den.eval_async(
        &format!("window.__spinnerComposite.start({SLEEP_SECONDS})"),
        Duration::from_secs(120),
    ) {
        let step = den.eval("String(window.__spinnerComposite.step)").unwrap_or_default();
        eprintln!("FAIL: start: {err} (step={step})");
        return 1;
    }

    let mut evidence = Evidence { required_checked: REQUIRED_CHECKED, ..Evidence::default() };
    let mut previous: Option<(u32, f64)> = None;
    let mut settle = 0;
    let started = Instant::now();
    for index in 0..MAX_SAMPLES {
        // An action leads its sample by a full interval, so WebKit commits the
        // new layout to the layer tree before the sample reads both.
        if let Some(action) = action_at(index) {
            perform(&den, action);
            evidence.actions.push((index, action));
        }
        // Samples keep a fixed cadence whatever each one costs.
        let tick = started + SAMPLE * (index as u32 + 1) - COMMIT;
        den.spin(tick.saturating_duration_since(Instant::now()));
        let raw = den.eval("window.__spinnerComposite.sample()").unwrap_or_default();
        let Ok(sample) = serde_json::from_str::<Sample>(&raw) else {
            eprintln!("FAIL: sample {index} unreadable: {raw}");
            return 1;
        };
        if sample.hidden {
            eprintln!("FAIL: sample {index}: {HIDDEN}");
            return 1;
        }
        evidence.samples += 1;
        evidence.woke |= sample.woke;
        if let Some(label) = &sample.label {
            *evidence.labels.entry(label.clone()).or_default() += 1;
        }
        evidence.elements = evidence.elements.max(sample.element.unwrap_or(0));

        let checked = sample.present && sample.running == Some(true) && sample.visible == Some(true);
        if !checked {
            previous = None;
            if evidence.woke && !sample.present {
                settle += 1;
                if settle >= SETTLE_SAMPLES {
                    break;
                }
            }
            continue;
        }
        let element = sample.element.expect("present spinner has an element");
        let rect = sample.rect.expect("present spinner has a rect");
        // WebKit commits a layout to the layer tree a frame or two after the page
        // measures it, so the layers are read only for a box that held still
        // across that wait.
        den.spin(COMMIT);
        let before = previous.filter(|(was, _)| *was == element).map(|(_, degrees)| degrees);
        let rotation = rotation_at(&den.web, rect, before);
        let again = den.eval("window.__spinnerComposite.sample()").unwrap_or_default();
        let still = serde_json::from_str::<Sample>(&again)
            .is_ok_and(|after| after.element == sample.element && after.centre == sample.centre);
        if !still {
            evidence.moving += 1;
            continue;
        }
        evidence.checked += 1;
        *evidence.rotations.entry(kind(&rotation)).or_default() += 1;
        let (passed, seen) = match rotation {
            SpinnerRotation::First { degrees } | SpinnerRotation::Advanced { degrees } => (true, Some(degrees)),
            SpinnerRotation::Frozen { degrees } => (false, Some(degrees)),
            _ => (false, None),
        };
        previous = seen.map(|degrees| (element, degrees));
        if !passed {
            evidence.failures += 1;
            if evidence.first_failures.len() < 10 {
                evidence.first_failures.push(Failure { sample: index, element, rect, previous: before, rotation });
            }
        }
    }

    let passed = evidence.failures == 0 && evidence.checked >= REQUIRED_CHECKED && evidence.woke;
    println!("SPINNER_COMPOSITE_EVIDENCE:{}", serde_json::to_string(&evidence).expect("encode evidence"));
    if passed {
        0
    } else {
        eprintln!(
            "FAIL: {} failing samples, {} checked of {} required, resumed={}",
            evidence.failures, evidence.checked, REQUIRED_CHECKED, evidence.woke
        );
        1
    }
}
