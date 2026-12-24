use super::logging::engine_failure_message;
use super::process::{child_state, EngineEnding};
use super::{ChildState, SidecarStartError, SidecarState};
use serde::{Deserialize, Serialize};
use std::io::{BufRead, BufReader, Read};
use std::process::ChildStdout;
use std::sync::atomic::Ordering;
use std::sync::mpsc;
use std::time::{Duration, Instant};

mod observation;

pub(super) const STARTUP_PROTOCOL_VERSION: u8 = 1;
pub(super) const STARTUP_RECORD_MAX_BYTES: usize = 16 * 1024;
pub(super) const STARTUP_RECV_POLL: Duration = Duration::from_millis(100);
pub(super) const STARTUP_STALL_AFTER: Duration = Duration::from_secs(5);
pub(super) const STARTUP_STALL_UPDATE: Duration = Duration::from_secs(1);

/// Closed set of startup failure wire codes shared with the Go engine.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct StartupFailureCodes {
    pub(super) store_locked: String,
    pub(super) credential_vault_custodian_absent: String,
    pub(super) credential_vault_custodian_unavailable: String,
    pub(super) credential_vault_launcher_refused: String,
    pub(super) credential_vault_identity_missing: String,
    pub(super) credential_vault_corrupt: String,
    pub(super) build_failed: String,
}

/// Values the engine and shell agree on; the engine embeds the same file.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct ShellContract {
    pub(super) store_instance_locked_exit: i32,
    pub(super) shutdown_budget_seconds: u64,
    pub(super) startup_failure_codes: StartupFailureCodes,
}

pub(super) fn shell_contract() -> &'static ShellContract {
    static CONTRACT: std::sync::OnceLock<ShellContract> = std::sync::OnceLock::new();
    CONTRACT.get_or_init(|| {
        serde_json::from_str(include_str!(
            "../../../../lycaon/internal/shellcontract/contract.json"
        ))
        .expect("embedded engine shell contract")
    })
}

#[derive(Debug, Clone, Copy, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub(super) enum StartupPhase {
    Launch,
    Observability,
    Store,
    UpgradeSnapshot,
    SchemaUpgrade,
    UpgradeValidation,
    Configuration,
    UserPath,
    Credentials,
    HostResources,
    Providers,
    Pricing,
    Tools,
    Agents,
    Sessions,
    Policy,
    Events,
    Workflows,
    Workers,
    Scan,
    Research,
    Grounding,
    Coordinator,
    Server,
    Services,
    Recovery,
    BackgroundWork,
    Binding,
    Ready,
}

#[derive(Debug, Clone, Copy, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub(super) enum StartupKind {
    Phase,
    Heartbeat,
    Ready,
    Failed,
    /// A change runs that must not be cut short; the engine ends after it.
    Changing,
    /// No such change runs any more.
    Settled,
    /// The engine's ordered shutdown began.
    Stopping,
}

#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct StartupRecord {
    pub(super) protocol: u8,
    pub(super) sequence: u64,
    pub(super) pid: u32,
    pub(super) kind: StartupKind,
    pub(super) phase: StartupPhase,
    pub(super) elapsed_ms: u64,
    #[serde(default)]
    pub(super) port: u16,
    #[serde(default)]
    pub(super) code: String,
}

#[derive(Debug, Clone, Copy, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub(super) enum StartupStatus {
    Starting,
    Stalled,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "snake_case")]
pub(super) struct StartupProgress {
    pub(super) protocol: u8,
    pub(super) status: StartupStatus,
    pub(super) phase: StartupPhase,
    pub(super) pid: u32,
    pub(super) sequence: u64,
    pub(super) elapsed_ms: u64,
    pub(super) silence_ms: u64,
}

#[derive(Debug, PartialEq, Eq)]
pub(super) enum StartupLineError {
    Io(String),
    ClosedMidRecord,
    RecordTooLarge { max_bytes: usize },
    InvalidUtf8(String),
}

impl std::fmt::Display for StartupLineError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Io(msg) => write!(f, "read engine startup protocol: {msg}"),
            Self::ClosedMidRecord => f.write_str("engine closed the startup protocol mid-record"),
            Self::RecordTooLarge { max_bytes } => {
                write!(f, "engine startup record exceeded {max_bytes} bytes")
            }
            Self::InvalidUtf8(msg) => write!(f, "engine startup record is not UTF-8: {msg}"),
        }
    }
}

pub(super) fn read_bounded_startup_line<R: BufRead>(
    reader: &mut R,
) -> Result<Option<String>, StartupLineError> {
    let mut bytes = Vec::with_capacity(512);
    loop {
        let available = reader
            .fill_buf()
            .map_err(|err| StartupLineError::Io(err.to_string()))?;
        if available.is_empty() {
            return if bytes.is_empty() {
                Ok(None)
            } else {
                Err(StartupLineError::ClosedMidRecord)
            };
        }
        let newline = available.iter().position(|byte| *byte == b'\n');
        let take = newline.map_or(available.len(), |index| index + 1);
        if bytes.len() + take > STARTUP_RECORD_MAX_BYTES {
            return Err(StartupLineError::RecordTooLarge {
                max_bytes: STARTUP_RECORD_MAX_BYTES,
            });
        }
        bytes.extend_from_slice(&available[..take]);
        reader.consume(take);
        if newline.is_some() {
            return String::from_utf8(bytes)
                .map(Some)
                .map_err(|err| StartupLineError::InvalidUtf8(err.to_string()));
        }
    }
}

/// Delivers startup records until the engine is ready, then follows how it ends
/// until end of file. `closed` drops with this reader, so its receiver
/// learns the moment a running engine exits.
pub(super) fn read_startup_records<R: Read>(
    stdout: R,
    tx: mpsc::Sender<Result<StartupRecord, String>>,
    closed: mpsc::Sender<()>,
    ending: &EngineEnding,
) {
    let _closed = closed;
    let mut reader = BufReader::new(stdout);
    loop {
        match read_bounded_startup_line(&mut reader) {
            Ok(None) => {
                let _ = tx.send(Err("engine closed the startup protocol before ready".into()));
                return;
            }
            Ok(Some(line)) => match serde_json::from_str::<StartupRecord>(&line) {
                Ok(record) => {
                    let kind = record.kind;
                    if tx.send(Ok(record)).is_err() {
                        return;
                    }
                    match kind {
                        StartupKind::Ready => {
                            follow_ending(&mut reader, ending);
                            return;
                        }
                        StartupKind::Failed => return,
                        StartupKind::Phase
                        | StartupKind::Heartbeat
                        | StartupKind::Changing
                        | StartupKind::Settled
                        | StartupKind::Stopping => {}
                    }
                }
                Err(err) => {
                    let _ = tx.send(Err(format!("invalid engine startup record: {err}")));
                    return;
                }
            },
            Err(err) => {
                let _ = tx.send(Err(err.to_string()));
                return;
            }
        }
    }
}

fn follow_ending<R: BufRead>(reader: &mut R, ending: &EngineEnding) {
    while let Ok(Some(line)) = read_bounded_startup_line(reader) {
        match serde_json::from_str::<StartupRecord>(&line).map(|record| record.kind) {
            Ok(StartupKind::Changing) => ending.report(true),
            Ok(StartupKind::Settled | StartupKind::Stopping) => ending.report(false),
            _ => {}
        }
    }
    // The pipe stays open to its end, whatever else the engine writes.
    let _ = std::io::copy(reader, &mut std::io::sink());
}

pub(super) fn validate_startup_record(
    record: &StartupRecord,
    child_pid: u32,
    previous_sequence: u64,
) -> Result<(), String> {
    if record.protocol != STARTUP_PROTOCOL_VERSION {
        return Err(format!(
            "engine startup protocol version {} is unsupported",
            record.protocol
        ));
    }
    if record.pid != child_pid {
        return Err(format!(
            "engine startup record pid {} does not match child {child_pid}",
            record.pid
        ));
    }
    if record.sequence != previous_sequence + 1 {
        return Err(format!(
            "engine startup sequence {} followed {previous_sequence}",
            record.sequence
        ));
    }
    match record.kind {
        StartupKind::Ready => {
            if record.phase != StartupPhase::Ready || record.port == 0 {
                return Err("engine ready record has no usable port".into());
            }
            if !record.code.is_empty() {
                return Err("engine ready record carries a failure code".into());
            }
        }
        StartupKind::Failed => {
            if record.code.trim().is_empty() {
                return Err("engine failure record has no code".into());
            }
            if record.phase == StartupPhase::Ready || record.port != 0 {
                return Err("engine failure record carries ready fields".into());
            }
        }
        StartupKind::Changing | StartupKind::Settled | StartupKind::Stopping => {
            return Err("engine reported its end before it was ready".into());
        }
        StartupKind::Phase | StartupKind::Heartbeat => {
            if record.phase == StartupPhase::Ready || record.port != 0 || !record.code.is_empty() {
                return Err("engine progress record carries terminal fields".into());
            }
        }
    }
    Ok(())
}

pub(super) fn startup_exit_error(code: Option<i32>) -> SidecarStartError {
    if code == Some(shell_contract().store_instance_locked_exit) {
        return SidecarStartError::StoreLocked(engine_failure_message(
            "another engine is already serving this store".to_string(),
        ));
    }
    SidecarStartError::Failed(engine_failure_message(format!(
        "engine exited before reporting ready (status {})",
        code.map_or_else(|| "unavailable".to_string(), |value| value.to_string())
    )))
}

pub(super) fn await_child_ready<F>(
    state: &SidecarState,
    child_pid: u32,
    stdout: ChildStdout,
    closed: mpsc::Sender<()>,
    emit: &F,
) -> Result<u16, SidecarStartError>
where
    F: Fn(StartupProgress),
{
    let (tx, rx) = mpsc::channel();
    let ending = state.follow_ending();
    std::thread::spawn(move || read_startup_records(stdout, tx, closed, &ending));

    let started = Instant::now();
    let mut last_record_at = started;
    let mut phase = StartupPhase::Launch;
    let mut sequence = 0;
    let mut last_stall_update: Option<Instant> = None;
    loop {
        if state.cancel_start.load(Ordering::Acquire) {
            return Err(SidecarStartError::Cancelled(
                "Engine startup was stopped.".into(),
            ));
        }
        match rx.recv_timeout(STARTUP_RECV_POLL) {
            Ok(Err(err)) => {
                if let ChildState::Exited(code) =
                    child_state(state.process.lock().unwrap().as_mut())
                {
                    return Err(startup_exit_error(code));
                }
                return Err(SidecarStartError::Failed(engine_failure_message(err)));
            }
            Ok(Ok(record)) => {
                if let Err(err) = validate_startup_record(&record, child_pid, sequence) {
                    return Err(SidecarStartError::Failed(engine_failure_message(err)));
                }
                let previous_sequence = sequence;
                sequence = record.sequence;
                phase = record.phase;
                last_record_at = Instant::now();
                last_stall_update = None;
                match record.kind {
                    StartupKind::Failed => {
                        observation::failed(&record, child_pid, previous_sequence);
                        let failure = match observation::EngineStartupFailureCode::from_wire(&record.code) {
                            Some(code) => code.to_start_error(record.phase),
                            None => SidecarStartError::Failed(engine_failure_message(format!(
                                "engine reported startup failure {} during {:?}",
                                record.code, record.phase
                            ))),
                        };
                        return Err(failure);
                    }
                    StartupKind::Ready => {
                        return Ok(record.port);
                    }
                    StartupKind::Changing | StartupKind::Settled | StartupKind::Stopping => {}
                    StartupKind::Phase | StartupKind::Heartbeat => {
                        emit(StartupProgress {
                            protocol: STARTUP_PROTOCOL_VERSION,
                            status: StartupStatus::Starting,
                            phase,
                            pid: child_pid,
                            sequence,
                            elapsed_ms: record.elapsed_ms,
                            silence_ms: 0,
                        });
                    }
                }
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                if let ChildState::Exited(code) =
                    child_state(state.process.lock().unwrap().as_mut())
                {
                    return Err(startup_exit_error(code));
                }
                return Err(SidecarStartError::Failed(engine_failure_message(
                    "engine startup protocol disconnected before ready".into(),
                )));
            }
            Err(mpsc::RecvTimeoutError::Timeout) => {
                if let ChildState::Exited(code) =
                    child_state(state.process.lock().unwrap().as_mut())
                {
                    return Err(startup_exit_error(code));
                }
                let silence = last_record_at.elapsed();
                let update_due = last_stall_update
                    .is_none_or(|last_update| last_update.elapsed() >= STARTUP_STALL_UPDATE);
                if silence >= STARTUP_STALL_AFTER && update_due {
                    last_stall_update = Some(Instant::now());
                    emit(StartupProgress {
                        protocol: STARTUP_PROTOCOL_VERSION,
                        status: StartupStatus::Stalled,
                        phase,
                        pid: child_pid,
                        sequence,
                        elapsed_ms: started.elapsed().as_millis() as u64,
                        silence_ms: silence.as_millis() as u64,
                    });
                }
            }
        }
    }
}
