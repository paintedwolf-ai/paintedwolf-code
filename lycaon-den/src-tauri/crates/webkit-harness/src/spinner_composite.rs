//! The composer spinner keeps its composited rotation through a parked command.
//!
//! Drives the harness Den with a manual model: one `command` call that runs
//! inline for the full inline wait and then parks, while the label changes, the
//! composer grows and shrinks, transcript disclosures above it open and close,
//! and the window resizes. On every sample where the spinner's CSS animation
//! runs and the spinner is visible, a composited layer at its rect must carry a
//! rotation whose angle differs from the previous sample's.

use std::collections::BTreeMap;
use std::time::Duration;

use composite_layers::{Composite, PageRect};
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
/// Not a multiple of the spinner's 0.75 s turn, so each sample presents a new angle.
const SAMPLE: Duration = Duration::from_millis(250);
/// Samples once the turn has resumed after the command, so the spinner's exit is seen.
const SETTLE_SAMPLES: usize = 40;
const MAX_SAMPLES: usize = (SLEEP_SECONDS as usize + 90) * 4;
/// Checked samples the command's run must cover, inline and parked.
const REQUIRED_CHECKED: usize = (SLEEP_SECONDS as usize - 5) * 4;
const RECT_TOLERANCE: f64 = 1.0;

#[derive(Deserialize)]
struct Sample {
    present: bool,
    woke: bool,
    element: Option<u32>,
    rect: Option<PageRect>,
    running: Option<bool>,
    visible: Option<bool>,
    label: Option<String>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Failure {
    sample: usize,
    element: Option<u32>,
    rect: Option<PageRect>,
    reason: &'static str,
    composite: Composite,
}

#[derive(Default, Serialize)]
#[serde(rename_all = "camelCase")]
struct Evidence {
    samples: usize,
    checked: usize,
    required_checked: usize,
    elements: u32,
    labels: BTreeMap<String, usize>,
    composite_kinds: BTreeMap<&'static str, usize>,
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

fn kind(composite: &Composite) -> &'static str {
    match composite {
        Composite::Layers { .. } => "layers",
        Composite::OutOfProcess => "outOfProcess",
        Composite::Unsupported => "unsupported",
    }
}

fn angle_moved(before: f64, after: f64) -> bool {
    let delta = (after - before).rem_euclid(360.0);
    delta.min(360.0 - delta) > 1.0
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
    for index in 0..MAX_SAMPLES {
        den.spin(SAMPLE);
        if let Some(action) = action_at(index) {
            perform(&den, action);
            evidence.actions.push((index, action));
        }
        let raw = den.eval("window.__spinnerComposite.sample()").unwrap_or_default();
        let Ok(sample) = serde_json::from_str::<Sample>(&raw) else {
            eprintln!("FAIL: sample {index} unreadable: {raw}");
            return 1;
        };
        let composite = composite_layers::read(&den.web);
        evidence.samples += 1;
        *evidence.composite_kinds.entry(kind(&composite)).or_default() += 1;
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
        evidence.checked += 1;
        let element = sample.element.expect("present spinner has an element");
        let rect = sample.rect.expect("present spinner has a rect");
        let rotation = match &composite {
            Composite::Layers { layers } => layers
                .iter()
                .find(|layer| layer.frame.matches(&rect, RECT_TOLERANCE))
                .map(|layer| layer.rotation_degrees),
            _ => None,
        };
        let reason = match (rotation, previous) {
            (None, _) => Some("no composited layer at the spinner's rect"),
            (Some(None), _) => Some("the layer at the spinner's rect presents no rotation"),
            (Some(Some(angle)), Some((was, before))) if was == element && !angle_moved(before, angle) => {
                Some("the presented angle did not change since the previous sample")
            }
            _ => None,
        };
        previous = rotation.flatten().map(|angle| (element, angle));
        if let Some(reason) = reason {
            evidence.failures += 1;
            if evidence.first_failures.len() < 10 {
                evidence.first_failures.push(Failure { sample: index, element: Some(element), rect: Some(rect), reason, composite });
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
