//! The composer spinner keeps its composited rotation through a parked command.
//!
//! Drives the harness Den with a manual model: one `command` call that runs
//! inline for the full inline wait and then parks, while the label changes, the
//! composer grows and shrinks, transcript disclosures above it open and close,
//! and the window resizes. On every sample where the spinner's CSS animation
//! runs and the spinner is visible, the shared reader must find the rotation at
//! its rect advanced since the previous sample (or first seen after a gap, or
//! unjudged when the reads drifted off the cadence).
//! This is the manual qualification of that reader against real WebKit, so it
//! needs a Mac with its console unlocked and fails at once on a hidden page.

use std::collections::BTreeMap;
use std::time::{Duration, Instant};

use composite_layers::{rotation_at, PageRect, Previous, SpinnerRotation};
use objc2::MainThreadMarker;
use objc2_foundation::NSSize;
use serde::{Deserialize, Serialize};

use crate::command_receipt_smoke::RETURNING_PERSON;
use crate::driver::Driver;
pub use crate::spinner_load::Load;
use crate::spinner_load::{start_load, LoadProcesses};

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

#[derive(Clone, Deserialize)]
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
    previous: Option<Previous>,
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
    /// Qualification under load: the condition, and samples read while the page was too busy to answer.
    load: Option<&'static str>,
    blocked: usize,
    advanced_under_load: usize,
    /// The window's and machine's conditions, read once while the turn is parked.
    host_conditions: Option<host_conditions::HostConditions>,
    pressure_after: Option<String>,
    /// Under load, every checked sample: index, verdict, presented angle, and whether the page was blocked.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    trail: Vec<(usize, &'static str, Option<f64>, bool)>,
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
        SpinnerRotation::Unjudged { .. } => "unjudged",
        SpinnerRotation::Frozen { .. } => "frozen",
        SpinnerRotation::Missing { .. } => "missing",
        SpinnerRotation::OutOfProcess => "outOfProcess",
        SpinnerRotation::Unsupported => "unsupported",
    }
}

/// The first parked sample: the command runs inline for the first 30 s.
const PARKED_SAMPLE: usize = 120;
/// Thirty seconds into the park, with any load well under way.
const CONDITIONS_SAMPLE: usize = PARKED_SAMPLE + 120;

pub fn run(url: &str, load: Option<Load>) -> i32 {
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
    let mut processes = LoadProcesses::new();
    if let Some(Load::Cpu) = load {
        start_load(&den, Load::Cpu, &mut processes);
    }
    if let Err(err) = den.eval_async(
        &format!("window.__spinnerComposite.start({SLEEP_SECONDS})"),
        Duration::from_secs(120),
    ) {
        let step = den.eval("String(window.__spinnerComposite.step)").unwrap_or_default();
        eprintln!("FAIL: start: {err} (step={step})");
        return 1;
    }

    let mut evidence = Evidence {
        required_checked: if load.is_some() { 0 } else { REQUIRED_CHECKED },
        load: load.map(Load::name),
        ..Evidence::default()
    };
    // The last sample the page answered, for reading layers while it is blocked.
    let mut answered: Option<Sample> = None;
    // The element, angle and time of the last judged read.
    let mut previous: Option<(u32, f64, Instant)> = None;
    let mut settle = 0;
    let mut load_active = matches!(load, Some(Load::Cpu));
    let started = Instant::now();
    for index in 0..MAX_SAMPLES {
        // An action leads its sample by a full interval, so WebKit commits the
        // new layout to the layer tree before the sample reads both.
        if let Some(action) = action_at(index) {
            perform(&den, action);
            evidence.actions.push((index, action));
        }
        if index == CONDITIONS_SAMPLE {
            evidence.host_conditions = Some(host_conditions::read(&den.window));
            if !processes.all_running() {
                eprintln!("FAIL: a load process exited before the turn finished, so the load was not applied");
                return 1;
            }
        }
        if index == PARKED_SAMPLE {
            if let Some(load @ (Load::PageBusy | Load::Memory)) = load {
                start_load(&den, load, &mut processes);
                load_active = true;
            }
        }
        // Samples keep a fixed cadence whatever each one costs.
        let tick = started + SAMPLE * (index as u32 + 1) - COMMIT;
        den.spin(tick.saturating_duration_since(Instant::now()));
        let raw = den.eval("window.__spinnerComposite.sample()").unwrap_or_default();
        let (sample, blocked) = match serde_json::from_str::<Sample>(&raw) {
            Ok(sample) => (sample, false),
            // A blocked page cannot lay out, so its last answer still places the spinner.
            Err(_) if matches!(load, Some(Load::PageBusy)) && answered.is_some() => {
                (answered.clone().expect("an earlier answer"), true)
            }
            Err(_) => {
                eprintln!("FAIL: sample {index} unreadable: {raw}");
                return 1;
            }
        };
        evidence.blocked += usize::from(blocked);
        if !blocked {
            answered = Some(sample.clone());
        }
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
        let read_at = Instant::now();
        let before = previous.filter(|(was, ..)| *was == element).map(|(_, degrees, at)| Previous {
            degrees,
            interval_ms: read_at.duration_since(at).as_secs_f64() * 1000.0,
            cadence_ms: SAMPLE.as_secs_f64() * 1000.0,
        });
        let rotation = rotation_at(&den.web, rect, before);
        let again = den.eval("window.__spinnerComposite.sample()").unwrap_or_default();
        let still = match serde_json::from_str::<Sample>(&again) {
            Ok(after) => after.element == sample.element && after.centre == sample.centre,
            Err(_) => blocked,
        };
        if !still {
            evidence.moving += 1;
            continue;
        }
        evidence.checked += 1;
        let rotation_kind = kind(&rotation);
        *evidence.rotations.entry(rotation_kind).or_default() += 1;
        if load_active && rotation_kind == "advanced" {
            evidence.advanced_under_load += 1;
        }
        let (passed, seen) = match rotation {
            SpinnerRotation::First { degrees }
            | SpinnerRotation::Advanced { degrees }
            | SpinnerRotation::Unjudged { degrees } => (true, Some(degrees)),
            SpinnerRotation::Frozen { degrees } => (false, Some(degrees)),
            _ => (false, None),
        };
        if load.is_some() {
            evidence.trail.push((index, kind(&rotation), seen, blocked));
        }
        previous = seen.map(|degrees| (element, degrees, read_at));
        if !passed {
            evidence.failures += 1;
            if evidence.first_failures.len() < 10 {
                evidence.first_failures.push(Failure { sample: index, element, rect, previous: before, rotation });
            }
        }
    }

    if matches!(load, Some(Load::PageBusy)) {
        den.eval("window.__spinnerComposite.stopBusy()");
    }
    drop(processes);
    if matches!(load, Some(Load::Memory)) {
        evidence.pressure_after = std::process::Command::new("memory_pressure")
            .arg("-Q")
            .output()
            .ok()
            .map(|output| String::from_utf8_lossy(&output.stdout).trim().to_string());
    }
    // A load run qualifies its verdicts, not its sample count, since the load may
    // slow sampling; it must still observe at least one judged rotation advance
    // and reach the park's conditions read.
    let advanced = evidence.rotations.get("advanced").copied().unwrap_or(0);
    let passed = evaluate_verdict(&evidence, load);
    println!("SPINNER_COMPOSITE_EVIDENCE:{}", serde_json::to_string(&evidence).expect("encode evidence"));
    if passed {
        0
    } else {
        eprintln!(
            "FAIL: {} failing samples, {} checked of {} required, {} judged advances, resumed={}",
            evidence.failures, evidence.checked, evidence.required_checked, advanced, evidence.woke
        );
        1
    }
}

fn evaluate_verdict(evidence: &Evidence, load: Option<Load>) -> bool {
    let advanced = evidence.rotations.get("advanced").copied().unwrap_or(0);
    let enough = evidence.checked >= evidence.required_checked
        && evidence.checked >= 1
        && advanced >= 1
        && (load.is_none()
            || (evidence.host_conditions.is_some() && evidence.advanced_under_load >= 1));
    evidence.failures == 0 && enough && evidence.woke
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn verdict_requires_judged_rotation_advance_with_and_without_load() {
        let mut no_load = Evidence {
            required_checked: REQUIRED_CHECKED,
            checked: REQUIRED_CHECKED,
            woke: true,
            ..Evidence::default()
        };
        no_load.rotations.insert("first", 1);
        no_load.rotations.insert("unjudged", REQUIRED_CHECKED - 1);
        assert!(!evaluate_verdict(&no_load, None), "zero judged advances must fail without load");

        no_load.rotations.insert("advanced", 1);
        assert!(evaluate_verdict(&no_load, None), "judged advance with required checks must pass");

        let mut under_load = Evidence {
            required_checked: 0,
            load: Some("cpu"),
            host_conditions: Some(host_conditions::HostConditions::Unsupported),
            woke: true,
            ..Evidence::default()
        };
        assert!(!evaluate_verdict(&under_load, Some(Load::Cpu)), "zero checked samples must fail under load");

        under_load.checked = 5;
        under_load.rotations.insert("first", 1);
        under_load.rotations.insert("unjudged", 4);
        assert!(!evaluate_verdict(&under_load, Some(Load::Cpu)), "zero judged advances must fail under load");

        under_load.rotations.insert("advanced", 1);
        assert!(
            !evaluate_verdict(&under_load, Some(Load::Cpu)),
            "advance observed only before load began must fail under load"
        );

        under_load.advanced_under_load = 1;
        assert!(evaluate_verdict(&under_load, Some(Load::Cpu)), "judged advance under load with conditions must pass");

        under_load.host_conditions = None;
        assert!(!evaluate_verdict(&under_load, Some(Load::Cpu)), "missing host conditions must fail under load");
    }
}
