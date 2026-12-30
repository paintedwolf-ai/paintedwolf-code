//! Choosing the device under `auto`.
//!
//! Every device this build can reach runs the reference batch, and the fastest one within the
//! requirement serves. Nothing about a device's kind decides: an integrated GPU that is fast
//! enough serves, and a discrete one that is not does not.
//!
//! The engine binary measures each candidate in a child process ([`EngineOptions::probe_exe`]),
//! because a faulty driver can crash its process outright; the crash then costs that candidate,
//! not the engine. The verdict persists in the cache directory, keyed by the engine build, the
//! checkpoint, the requirement and the hardware, so later launches load the chosen device
//! straight away and a machine where nothing qualifies refuses without loading anything. A
//! launch that dies while loading its device leaves a marker naming it, and the next launch
//! measures again without that device.

use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};

use crate::device::DeviceChoice;
use crate::engine::{Engine, EngineOptions, Prepared, millis};
use crate::error::{Error, MeasureFailureKind, Result};
use crate::protocol::ProbeReport;

const VERDICT_FILE: &str = "devices.json";
/// Names the device a launch is loading; removed once it serves.
const LOADING_FILE: &str = "devices.loading";
/// How long one child measurement may take: loading the checkpoint and compiling a GPU's
/// kernels for the first time.
const PROBE_TIMEOUT: Duration = Duration::from_secs(180);

/// What a verdict was measured against; any change measures again.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
struct Basis {
    build: String,
    checkpoint: String,
    qualify_ms: Option<f64>,
    hardware: Vec<String>,
}

/// One candidate's result. A candidate stopped early by a faster one or by the requirement
/// records the run that stopped it.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
struct Measured {
    device: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    probe_ms: Option<f64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    failure_kind: Option<MeasureFailureKind>,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
struct Verdict {
    basis: Basis,
    /// The device that serves, or none when no candidate qualified.
    chosen: Option<String>,
    measured: Vec<Measured>,
}

/// Load onto the fastest qualifying device.
pub(crate) fn choose(prepared: &Prepared, opts: &EngineOptions) -> Result<Engine> {
    choose_from(prepared, opts, &DeviceChoice::candidates())
}

/// [`choose`] among `candidates`. None at all is a machine the engine does not run on, which
/// needs no measurement and no verdict.
fn choose_from(prepared: &Prepared, opts: &EngineOptions, candidates: &[DeviceChoice]) -> Result<Engine> {
    if candidates.is_empty() {
        return Err(Error::NoGpu);
    }
    let basis = Basis {
        build: build_id(),
        checkpoint: prepared.label().to_string(),
        qualify_ms: opts.qualify.map(|d| d.as_secs_f64() * 1000.0),
        hardware: candidates.iter().map(|c| c.hardware_key()).collect(),
    };
    let dir = opts.cache_dir.as_deref();
    let crashed = dir.and_then(|d| std::fs::read_to_string(d.join(LOADING_FILE)).ok());
    let previous = dir.and_then(|d| read(&d.join(VERDICT_FILE))).filter(|v| v.basis == basis);

    if let Some(device) = &crashed {
        eprintln!("bialy: the last launch did not finish loading {device}; measuring again without it");
    } else if let Some(verdict) = &previous {
        match verdict.chosen.as_deref().map(str::parse::<DeviceChoice>) {
            None => return Err(no_capable_device(&verdict.measured)),
            Some(Ok(choice)) => {
                if let Some(engine) = load_chosen(prepared, choice, opts, None)? {
                    return Ok(engine);
                }
                eprintln!("bialy: {choice} no longer meets the requirement; measuring again");
            }
            Some(Err(_)) => {}
        }
    }

    let excluded = crashed.as_deref().map(str::trim);
    let mut measured = measure(prepared, candidates, opts, excluded);
    let mut ranked: Vec<&Measured> = measured
        .iter()
        .filter(|m| m.error.is_none() && m.probe_ms.is_some_and(|ms| qualifies_ms(ms, opts.qualify)))
        .collect();
    ranked.sort_by(|a, b| a.probe_ms.partial_cmp(&b.probe_ms).unwrap_or(std::cmp::Ordering::Equal));
    let winner = ranked.first().map(|m| (m.device.clone(), m.probe_ms));
    let engine = match winner {
        Some((device, probe_ms)) => {
            let choice: DeviceChoice = device.parse()?;
            let recorded = probe_ms.map(|ms| Duration::from_secs_f64(ms / 1000.0));
            match load_chosen(prepared, choice, opts, recorded)? {
                Some(engine) => Some(engine),
                None => {
                    if let Some(m) = measured.iter_mut().find(|m| m.device == device) {
                        m.failure_kind = Some(MeasureFailureKind::LoadFailed);
                        m.error = Some("measured, but did not load in the engine".into());
                    }
                    None
                }
            }
        }
        None => None,
    };
    let verdict = Verdict {
        basis,
        chosen: engine.as_ref().map(|e| e.identity().device.clone()),
        measured,
    };
    if let Some(dir) = dir {
        match write(&dir.join(VERDICT_FILE), &verdict) {
            // The verdict now records the device that died, so the marker has served.
            Ok(()) if crashed.is_some() => {
                let _ = std::fs::remove_file(dir.join(LOADING_FILE));
            }
            Ok(()) => {}
            Err(e) => eprintln!("bialy: device verdict not saved: {e}"),
        }
    }
    engine.ok_or_else(|| no_capable_device(&verdict.measured))
}

/// Load `choice` in this process under the loading marker. Without a `measured` time the
/// device is probed again and must still qualify. Head file failures propagate as `Err`
/// instead of being recorded as device failures.
fn load_chosen(
    prepared: &Prepared,
    choice: DeviceChoice,
    opts: &EngineOptions,
    measured: Option<Duration>,
) -> Result<Option<Engine>> {
    let marker = opts.cache_dir.as_deref().map(|d| d.join(LOADING_FILE));
    if let Some(marker) = &marker
        && let Err(e) = write_atomically(marker, choice.to_string().as_bytes())
    {
        eprintln!("bialy: loading marker not written: {e}");
    }
    let result = (|| -> Result<Option<Engine>> {
        let base_opts = EngineOptions { heads: Vec::new(), ..opts.clone() };
        let Ok(mut engine) = Engine::on(prepared, choice, &base_opts) else {
            return Ok(None);
        };
        engine.load_heads(prepared, &opts.heads)?;
        let elapsed = match measured {
            Some(elapsed) => elapsed,
            None => match engine.probe().ok().filter(|t| qualifies(*t, opts.qualify)) {
                Some(t) => t,
                None => return Ok(None),
            },
        };
        engine.record_probe(elapsed);
        Ok(Some(engine))
    })();
    if let Some(marker) = &marker {
        let _ = std::fs::remove_file(marker);
    }
    result
}

/// Measure every candidate but `excluded`, each stopping once it is slower than the requirement
/// or the fastest so far.
fn measure(
    prepared: &Prepared,
    candidates: &[DeviceChoice],
    opts: &EngineOptions,
    excluded: Option<&str>,
) -> Vec<Measured> {
    let mut best: Option<Duration> = None;
    let mut measured = Vec::with_capacity(candidates.len());
    for &choice in candidates {
        let device = choice.to_string();
        if excluded == Some(device.as_str()) {
            measured.push(Measured {
                device,
                probe_ms: None,
                failure_kind: Some(MeasureFailureKind::CrashDuringLoad),
                error: Some("the engine died while loading it".into()),
            });
            continue;
        }
        let ceiling = match (best, opts.qualify) {
            (Some(t), Some(limit)) => Some(t.min(limit)),
            (Some(t), None) => Some(t),
            (None, limit) => limit,
        };
        let started = Instant::now();
        let result = match &opts.probe_exe {
            Some(exe) => probe_in_child(exe, choice, opts, ceiling),
            None => {
                let probe_opts = EngineOptions { heads: Vec::new(), ..opts.clone() };
                Engine::on(prepared, choice, &probe_opts)
                    .and_then(|e| e.probe_within(ceiling))
                    .map_err(|e| (MeasureFailureKind::DeviceUnavailable, e))
            }
        };
        match result {
            Ok(elapsed) => {
                eprintln!(
                    "bialy: {device} reference batch {:.1} ms ({:.1} s with loading)",
                    millis(elapsed),
                    started.elapsed().as_secs_f64()
                );
                if qualifies(elapsed, opts.qualify) && best.is_none_or(|t| elapsed < t) {
                    best = Some(elapsed);
                }
                measured.push(Measured {
                    device,
                    probe_ms: Some(elapsed.as_secs_f64() * 1000.0),
                    failure_kind: None,
                    error: None,
                });
            }
            Err((kind, e)) => {
                eprintln!("bialy: {device} unavailable: {e}");
                measured.push(Measured {
                    device,
                    probe_ms: None,
                    failure_kind: Some(kind),
                    error: Some(e.to_string()),
                });
            }
        }
    }
    measured
}

/// Run `exe probe` for one candidate and read the time it reports.
fn probe_in_child(
    exe: &Path,
    choice: DeviceChoice,
    opts: &EngineOptions,
    ceiling: Option<Duration>,
) -> std::result::Result<Duration, (MeasureFailureKind, Error)> {
    let mut command = Command::new(exe);
    command
        .arg("probe")
        .arg("--model")
        .arg(&opts.model_dir)
        .arg("--device")
        .arg(choice.to_string())
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit());
    if let Some(limit) = ceiling {
        command
            .arg("--qualify-ms")
            .arg(format!("{}", limit.as_secs_f64() * 1000.0));
    }
    if !opts.dtype.is_empty() {
        command.arg("--dtype").arg(&opts.dtype);
    }
    if let Some(dir) = &opts.cache_dir {
        command.arg("--cache-dir").arg(dir);
    }
    if let Some(path) = &opts.metallib {
        command.arg("--metallib").arg(path);
    }
    let fail = |kind: MeasureFailureKind, why: String| {
        (kind, Error::Device(format!("{choice} probe {why}")))
    };
    let mut child = command
        .spawn()
        .map_err(|e| fail(MeasureFailureKind::ProbeSpawnFailed, format!("did not start: {e}")))?;
    let started = Instant::now();
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) if started.elapsed() > PROBE_TIMEOUT => {
                let _ = child.kill();
                let _ = child.wait();
                return Err(fail(
                    MeasureFailureKind::ProbeTimeout,
                    format!("took longer than {} s", PROBE_TIMEOUT.as_secs()),
                ));
            }
            Ok(None) => std::thread::sleep(Duration::from_millis(50)),
            Err(e) => {
                return Err(fail(
                    MeasureFailureKind::ProbeWaitFailed,
                    format!("could not be waited on: {e}"),
                ));
            }
        }
    };
    let mut stdout = String::new();
    if let Some(mut out) = child.stdout.take() {
        use std::io::Read;
        let _ = out.read_to_string(&mut stdout);
    }
    if !status.success() {
        return Err(fail(MeasureFailureKind::ProbeExited, format!("exited with {status}")));
    }
    let report: ProbeReport = serde_json::from_str(stdout.trim()).map_err(|e| {
        fail(MeasureFailureKind::ProbeInvalidReport, format!("reported {:?}: {e}", stdout.trim()))
    })?;
    Ok(Duration::from_secs_f64(report.probe_ms / 1000.0))
}

fn qualifies(elapsed: Duration, requirement: Option<Duration>) -> bool {
    requirement.is_none_or(|limit| elapsed <= limit)
}

fn qualifies_ms(ms: f64, requirement: Option<Duration>) -> bool {
    requirement.is_none_or(|limit| ms <= limit.as_secs_f64() * 1000.0)
}

fn no_capable_device(measured: &[Measured]) -> Error {
    let summary = measured
        .iter()
        .map(|m| match (m.probe_ms, &m.error) {
            (Some(ms), _) => format!("{} {ms:.1} ms", m.device),
            (None, Some(e)) => format!("{} failed ({e})", m.device),
            (None, None) => m.device.clone(),
        })
        .collect::<Vec<_>>()
        .join(", ");
    let failures = measured.iter().filter_map(|m| m.failure_kind).collect();
    Error::NoCapableDevice { summary, failures }
}

/// The running executable's size and modification time: a rebuilt or updated engine measures
/// again.
fn build_id() -> String {
    std::env::current_exe()
        .and_then(std::fs::metadata)
        .map(|meta| {
            let modified = meta
                .modified()
                .ok()
                .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok())
                .map_or(0, |d| d.as_secs());
            format!("{}:{modified}", meta.len())
        })
        .unwrap_or_default()
}

fn read(path: &Path) -> Option<Verdict> {
    serde_json::from_slice(&std::fs::read(path).ok()?).ok()
}

fn write(path: &Path, verdict: &Verdict) -> std::io::Result<()> {
    write_atomically(path, &serde_json::to_vec_pretty(verdict)?)
}

/// Write through a sibling file so a reader never sees half of it.
fn write_atomically(path: &Path, data: &[u8]) -> std::io::Result<()> {
    let dir = path.parent().map(Path::to_path_buf).unwrap_or_else(|| PathBuf::from("."));
    std::fs::create_dir_all(&dir)?;
    let name = path.file_name().and_then(|n| n.to_str()).unwrap_or("file");
    let staged = dir.join(format!(".{name}.{}", std::process::id()));
    std::fs::write(&staged, data)?;
    std::fs::rename(&staged, path)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{scratch_dir, write_tiny_checkpoint};

    /// `auto` over the CPU alone: the selection mechanics do not depend on the device kind,
    /// and the test hosts have no GPU to rely on.
    fn auto(opts: &EngineOptions) -> Result<Engine> {
        choose_from(&Prepared::read(&opts.model_dir)?, opts, &[DeviceChoice::Cpu])
    }

    #[test]
    fn no_device_at_all_is_its_own_refusal_and_measures_nothing() {
        let dir = scratch_dir("select-no-gpu");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let opts = options(&dir, &cache, Some(Duration::from_secs(60)));
        let err = choose_from(&Prepared::read(&dir).unwrap(), &opts, &[]).unwrap_err();
        assert!(matches!(err, Error::NoGpu), "{err}");
        assert!(!cache.join(VERDICT_FILE).exists());
    }

    /// A requirement every in-process measurement meets, however slowly the host runs.
    const ANY_TIME: Duration = Duration::MAX;

    fn options(dir: &Path, cache: &Path, qualify: Option<Duration>) -> EngineOptions {
        EngineOptions {
            model_dir: dir.to_path_buf(),
            device: DeviceChoice::Auto,
            qualify,
            cache_dir: Some(cache.to_path_buf()),
            ..Default::default()
        }
    }

    /// A stand-in for the engine binary's `probe` command, run from a shell script.
    fn fake_probe(dir: &Path, body: &str) -> PathBuf {
        use std::os::unix::fs::PermissionsExt;
        let path = dir.join("fake-bialy");
        std::fs::write(&path, format!("#!/bin/sh\n{body}\n")).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
        path
    }

    #[test]
    fn auto_serves_a_qualifying_device_and_remembers_it() {
        let dir = scratch_dir("select-ok");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let opts = options(&dir, &cache, Some(ANY_TIME));
        let engine = auto(&opts).unwrap();
        assert!(engine.identity().probe_ms.is_some());
        let verdict = read(&cache.join(VERDICT_FILE)).unwrap();
        assert_eq!(verdict.chosen.as_deref(), Some(engine.identity().device.as_str()));
        assert_eq!(verdict.measured.len(), 1);
        assert!(!cache.join(LOADING_FILE).exists());

        // A later launch takes the remembered device without measuring the others.
        let again = auto(&opts).unwrap();
        assert_eq!(again.identity().device, engine.identity().device);
    }

    #[test]
    fn nothing_qualifying_is_refused_and_remembered() {
        let dir = scratch_dir("select-none");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let mut opts = options(&dir, &cache, Some(Duration::from_millis(1)));
        opts.probe_exe = Some(fake_probe(&dir, r#"echo '{"probe_ms": 5.0}'"#));
        let err = auto(&opts).unwrap_err();
        assert!(matches!(err, Error::NoCapableDevice { ref summary, .. } if summary.contains("cpu")), "{err}");
        let verdict = read(&cache.join(VERDICT_FILE)).unwrap();
        assert!(verdict.chosen.is_none());

        // The remembered refusal holds until something it was measured against changes,
        // even if the probe executable would now report a fast time.
        let same_basis_fast = EngineOptions {
            probe_exe: Some(fake_probe(&dir, r#"echo '{"probe_ms": 0.5}'"#)),
            ..opts.clone()
        };
        assert!(matches!(auto(&same_basis_fast).unwrap_err(), Error::NoCapableDevice { .. }));

        // Changing the requirement invalidates the cached refusal and succeeds.
        let relaxed = EngineOptions { qualify: Some(Duration::from_secs(10)), ..same_basis_fast };
        assert!(auto(&relaxed).is_ok());

        // Cached success is reused without invoking the child probe again.
        let cached_ok = EngineOptions {
            probe_exe: Some(fake_probe(&dir, "exit 99")),
            ..relaxed
        };
        assert!(auto(&cached_ok).is_ok());
    }

    #[test]
    fn missing_head_is_not_saved_as_device_failure() {
        let dir = scratch_dir("select-head-err");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let missing_head = dir.join("missing.safetensors");
        let mut opts = options(&dir, &cache, Some(Duration::from_secs(60)));
        opts.heads = vec![("turn-load".into(), missing_head)];
        let err = auto(&opts).unwrap_err();
        assert!(
            !matches!(err, Error::NoCapableDevice { .. }),
            "head failure must not become NoCapableDevice: {err}"
        );
        assert!(
            !cache.join(VERDICT_FILE).exists(),
            "head failure must not write a device verdict"
        );

        // With the head fixed (no missing head), the same cache starts cleanly.
        opts.heads.clear();
        assert!(auto(&opts).is_ok());
    }

    #[test]
    fn probe_in_child_passes_exact_fractional_ceiling() {
        let dir = scratch_dir("select-frac-ceiling");
        write_tiny_checkpoint(&dir);
        let captured = dir.join("captured-limit.txt");
        let script = format!(
            r#"prev=""
for a in "$@"; do
  if [ "$prev" = "--qualify-ms" ]; then echo "$a" > "{}"; fi
  prev="$a"
done
echo '{{"probe_ms": 5.4}}'"#,
            captured.display()
        );
        let opts = options(&dir, &dir.join("cache"), Some(Duration::from_secs(10)));
        let exe = fake_probe(&dir, &script);
        let got = probe_in_child(&exe, DeviceChoice::Cpu, &opts, Some(Duration::from_micros(5800)))
            .unwrap();
        assert!((got.as_secs_f64() * 1000.0 - 5.4).abs() < 1e-3);
        let arg = std::fs::read_to_string(&captured).unwrap();
        assert_eq!(arg.trim(), "5.8", "child must receive exact fractional limit 5.8");
    }

    #[test]
    fn fastest_eligible_candidate_wins_in_both_orders() {
        let dir = scratch_dir("select-fastest-order");
        write_tiny_checkpoint(&dir);
        let prepared = Prepared::read(&dir).unwrap();
        for (first, second) in [(5.04_f64, 5.01_f64), (5.01_f64, 5.04_f64)] {
            let counter = dir.join(format!("call-{first}-{second}.txt"));
            let script = format!(
                r#"if [ ! -f "{0}" ]; then
  echo 1 > "{0}"
  echo '{{"probe_ms": {1}}}'
else
  echo '{{"probe_ms": {2}}}'
fi"#,
                counter.display(),
                first,
                second
            );
            let mut opts = options(&dir, &dir.join(format!("c-{first}-{second}")), None);
            opts.probe_exe = Some(fake_probe(&dir, &script));
            let engine =
                choose_from(&prepared, &opts, &[DeviceChoice::Cpu, DeviceChoice::Cpu]).unwrap();
            assert_eq!(engine.identity().probe_ms, Some(5.0));
        }
    }

    #[test]
    fn without_a_requirement_the_fastest_device_serves() {
        let dir = scratch_dir("select-any");
        write_tiny_checkpoint(&dir);
        let opts = EngineOptions {
            model_dir: dir.to_path_buf(),
            device: DeviceChoice::Auto,
            ..Default::default()
        };
        assert!(auto(&opts).unwrap().identity().probe_ms.is_some());
    }

    #[test]
    fn a_child_measurement_serves_the_device_it_reports() {
        let dir = scratch_dir("select-child");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let mut opts = options(&dir, &cache, Some(Duration::from_secs(60)));
        opts.probe_exe = Some(fake_probe(&dir, r#"echo '{"probe_ms": 4.2}'"#));
        let engine = auto(&opts).unwrap();
        assert_eq!(engine.identity().probe_ms, Some(4.2));
    }

    #[test]
    fn a_crashing_child_costs_its_candidate_not_the_engine() {
        let dir = scratch_dir("select-crash");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let mut opts = options(&dir, &cache, Some(Duration::from_secs(60)));
        opts.probe_exe = Some(fake_probe(&dir, "kill -SEGV $$"));
        let err = auto(&opts).unwrap_err();
        assert!(
            matches!(err, Error::NoCapableDevice { ref failures, .. } if failures.contains(&MeasureFailureKind::ProbeExited)),
            "{err}"
        );
        // A fresh cache, or the remembered refusal would answer.
        opts.cache_dir = Some(dir.join("cache-garbled"));
        opts.probe_exe = Some(fake_probe(&dir, "echo not json"));
        let err = auto(&opts).unwrap_err();
        assert!(
            matches!(err, Error::NoCapableDevice { ref failures, .. } if failures.contains(&MeasureFailureKind::ProbeInvalidReport)),
            "{err}"
        );
    }

    #[test]
    fn a_launch_that_died_loading_its_device_measures_again_without_it() {
        let dir = scratch_dir("select-died");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let opts = options(&dir, &cache, Some(ANY_TIME));
        let first = auto(&opts).unwrap();
        let device = first.identity().device.clone();
        drop(first);
        std::fs::write(cache.join(LOADING_FILE), &device).unwrap();

        let next = auto(&opts);
        let verdict = read(&cache.join(VERDICT_FILE)).unwrap();
        let record = verdict.measured.iter().find(|m| m.device == device).unwrap();
        assert_eq!(record.failure_kind, Some(MeasureFailureKind::CrashDuringLoad), "{record:?}");
        assert_ne!(verdict.chosen.as_deref(), Some(device.as_str()));
        assert_eq!(next.is_ok(), verdict.chosen.is_some());
        assert!(!cache.join(LOADING_FILE).exists());
    }

    #[test]
    fn sub_tenth_over_limit_is_refused_without_rounding() {
        let dir = scratch_dir("select-exact-limit");
        write_tiny_checkpoint(&dir);
        let cache = dir.join("cache");
        let mut opts = options(&dir, &cache, Some(Duration::from_millis(5)));
        opts.probe_exe = Some(fake_probe(&dir, r#"echo '{"probe_ms": 5.04}'"#));
        let err = auto(&opts).unwrap_err();
        assert!(matches!(err, Error::NoCapableDevice { .. }), "{err}");

        opts.cache_dir = Some(dir.join("cache-at-limit"));
        opts.probe_exe = Some(fake_probe(&dir, r#"echo '{"probe_ms": 5.0}'"#));
        assert!(auto(&opts).is_ok());
    }

    #[test]
    fn the_refusal_names_every_candidate() {
        let err = no_capable_device(&[
            Measured {
                device: "vulkan:0".into(),
                probe_ms: Some(812.0),
                failure_kind: None,
                error: None,
            },
            Measured {
                device: "cpu".into(),
                probe_ms: None,
                failure_kind: Some(MeasureFailureKind::DeviceUnavailable),
                error: Some("boom".into()),
            },
        ]);
        assert_eq!(err.to_string(), "no device meets the speed requirement: vulkan:0 812.0 ms, cpu failed (boom)");
    }
}
