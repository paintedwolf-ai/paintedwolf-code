//! Public metadata from an actual validated failed startup, never the startup frame.

use super::{
    shell_contract, validate_startup_record, StartupFailureCodes, StartupKind, StartupPhase,
    StartupRecord,
};
use crate::sidecar::logging::engine_failure_message;
use crate::sidecar::SidecarStartError;
use serde_json::{json, Value};
use std::io::Write;

const PREFIX: &str = "Native startup outcome: ";

/// Closed set of structured startup failure codes emitted by the Go engine.
/// Wire strings are owned by `lycaon/internal/shellcontract/contract.json`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum EngineStartupFailureCode {
    StoreLocked,
    CredentialVaultCustodianAbsent,
    CredentialVaultCustodianUnavailable,
    CredentialVaultLauncherRefused,
    CredentialVaultIdentityMissing,
    CredentialVaultCorrupt,
    BuildFailed,
}

impl EngineStartupFailureCode {
    pub(super) const ALL: [Self; 7] = [
        Self::StoreLocked,
        Self::CredentialVaultCustodianAbsent,
        Self::CredentialVaultCustodianUnavailable,
        Self::CredentialVaultLauncherRefused,
        Self::CredentialVaultIdentityMissing,
        Self::CredentialVaultCorrupt,
        Self::BuildFailed,
    ];

    pub(super) fn from_wire(code: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|variant| variant.as_str() == code)
    }

    pub(super) fn as_str(self) -> &'static str {
        // Exhaustive destructure + exhaustive match ensure neither contract
        // fields nor enum variants can drift without a compile error.
        let StartupFailureCodes {
            store_locked,
            credential_vault_custodian_absent,
            credential_vault_custodian_unavailable,
            credential_vault_launcher_refused,
            credential_vault_identity_missing,
            credential_vault_corrupt,
            build_failed,
        } = &shell_contract().startup_failure_codes;
        match self {
            Self::StoreLocked => store_locked,
            Self::CredentialVaultCustodianAbsent => credential_vault_custodian_absent,
            Self::CredentialVaultCustodianUnavailable => credential_vault_custodian_unavailable,
            Self::CredentialVaultLauncherRefused => credential_vault_launcher_refused,
            Self::CredentialVaultIdentityMissing => credential_vault_identity_missing,
            Self::CredentialVaultCorrupt => credential_vault_corrupt,
            Self::BuildFailed => build_failed,
        }
    }

    pub(super) fn to_start_error(self, phase: StartupPhase) -> SidecarStartError {
        match self {
            Self::StoreLocked => SidecarStartError::StoreLocked(engine_failure_message(
                "another engine is already serving this store".into(),
            )),
            Self::CredentialVaultCustodianAbsent => {
                SidecarStartError::CredentialVaultCustodianAbsent(engine_failure_message(
                    "the protected credential custodian is absent".into(),
                ))
            }
            Self::CredentialVaultCustodianUnavailable => {
                SidecarStartError::CredentialVaultCustodianUnavailable(engine_failure_message(
                    "the protected credential custodian is unavailable".into(),
                ))
            }
            Self::CredentialVaultLauncherRefused => {
                SidecarStartError::CredentialVaultLauncherRefused(
                    "Open the installed desktop app; encrypted credentials are preserved.".into(),
                )
            }
            Self::CredentialVaultIdentityMissing => {
                SidecarStartError::CredentialVaultIdentityMissing(
                    "The credential vault key is missing; restore it or reset the vault.".into(),
                )
            }
            Self::CredentialVaultCorrupt => SidecarStartError::CredentialVaultCorrupt(
                engine_failure_message(
                    "the encrypted credential vault or its identity is damaged".into(),
                ),
            ),
            Self::BuildFailed => SidecarStartError::Failed(engine_failure_message(format!(
                "engine reported startup failure {} during {:?}",
                self.as_str(),
                phase
            ))),
        }
    }
}

fn document(record: &StartupRecord, child_pid: u32, previous_sequence: u64) -> Option<Value> {
    if record.kind != StartupKind::Failed || child_pid == 0
        || previous_sequence.checked_add(1) != Some(record.sequence) {
        return None;
    }
    // Reuse the startup owner's validator; observing never introduces another policy.
    validate_startup_record(record, child_pid, previous_sequence).ok()?;
    let code = EngineStartupFailureCode::from_wire(&record.code)?.as_str();
    Some(json!({
        "format_version": 1, "protocol": record.protocol, "pid": record.pid,
        "sequence": record.sequence, "kind": "failed", "phase": record.phase,
        "elapsed_ms": record.elapsed_ms, "code": code,
    }))
}

fn write_failed(writer: &mut impl Write, record: &StartupRecord, child_pid: u32, previous_sequence: u64) {
    if let Some(row) = document(record, child_pid, previous_sequence) {
        // An unavailable diagnostic sink cannot change startup failure or cleanup.
        let _ = writeln!(writer, "{PREFIX}{row}");
    }
}

pub(super) fn failed(record: &StartupRecord, child_pid: u32, previous_sequence: u64) {
    write_failed(&mut std::io::stderr().lock(), record, child_pid, previous_sequence);
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::sidecar::startup::StartupPhase;

    fn failed(code: &str) -> StartupRecord {
        StartupRecord { protocol: 1, sequence: 2, pid: 4242, kind: StartupKind::Failed,
            phase: StartupPhase::Credentials, elapsed_ms: 17, port: 0, code: code.into() }
    }

    #[test]
    fn failed_terminal_serializes_only_the_exact_public_schema_and_known_codes() {
        // Read literal wire codes directly from the contract JSON rather than deriving them from as_str().
        let contract: Value = serde_json::from_str(include_str!(
            "../../../../../lycaon/internal/shellcontract/contract.json"
        ))
        .unwrap();
        let codes = contract["startup_failure_codes"].as_object().unwrap();
        let cases: [(&str, EngineStartupFailureCode); 7] = [
            ("store_locked", EngineStartupFailureCode::StoreLocked),
            ("credential_vault_custodian_absent", EngineStartupFailureCode::CredentialVaultCustodianAbsent),
            ("credential_vault_custodian_unavailable", EngineStartupFailureCode::CredentialVaultCustodianUnavailable),
            ("credential_vault_launcher_refused", EngineStartupFailureCode::CredentialVaultLauncherRefused),
            ("credential_vault_identity_missing", EngineStartupFailureCode::CredentialVaultIdentityMissing),
            ("credential_vault_corrupt", EngineStartupFailureCode::CredentialVaultCorrupt),
            ("build_failed", EngineStartupFailureCode::BuildFailed),
        ];
        assert_eq!(codes.len(), cases.len());
        for (field, expected_kind) in cases {
            let code = codes[field].as_str().unwrap();
            assert_eq!(EngineStartupFailureCode::from_wire(code), Some(expected_kind));
            assert_eq!(expected_kind.as_str(), code);
            let err = expected_kind.to_start_error(StartupPhase::Credentials);
            let matched = match expected_kind {
                EngineStartupFailureCode::StoreLocked => {
                    matches!(err, SidecarStartError::StoreLocked(_))
                }
                EngineStartupFailureCode::CredentialVaultCustodianAbsent => {
                    matches!(err, SidecarStartError::CredentialVaultCustodianAbsent(_))
                }
                EngineStartupFailureCode::CredentialVaultCustodianUnavailable => {
                    matches!(err, SidecarStartError::CredentialVaultCustodianUnavailable(_))
                }
                EngineStartupFailureCode::CredentialVaultLauncherRefused => {
                    matches!(err, SidecarStartError::CredentialVaultLauncherRefused(_))
                }
                EngineStartupFailureCode::CredentialVaultIdentityMissing => {
                    matches!(err, SidecarStartError::CredentialVaultIdentityMissing(_))
                }
                EngineStartupFailureCode::CredentialVaultCorrupt => {
                    matches!(err, SidecarStartError::CredentialVaultCorrupt(_))
                }
                EngineStartupFailureCode::BuildFailed => {
                    matches!(err, SidecarStartError::Failed(_))
                }
            };
            assert!(matched, "unexpected start error variant for {code}");
            let record = failed(code);
            let row = document(&record, 4242, 1).unwrap();
            assert_eq!(row, json!({"format_version":1, "protocol":1, "pid":4242, "sequence":2,
                "kind":"failed", "phase":"credentials", "elapsed_ms":17, "code":code}));
            let mut bytes = Vec::new();
            write_failed(&mut bytes, &record, 4242, 1);
            let output = String::from_utf8(bytes).unwrap();
            assert_eq!(output.lines().count(), 1);
            assert!(output.starts_with(PREFIX));
            assert_eq!(serde_json::from_str::<Value>(output.trim_end().strip_prefix(PREFIX).unwrap()).unwrap(), row);
        }
        // Unknown wire codes return None and are never serialized as known codes.
        assert_eq!(EngineStartupFailureCode::from_wire("unknown_wire_code"), None);
    }

    #[test]
    fn unvalidated_pid_sequence_protocol_and_terminal_shape_never_reach_the_sink() {
        for (child_pid, previous) in [(7, 1), (4242, 0), (0, 1), (4242, u64::MAX)] {
            let mut bytes = Vec::new();
            write_failed(&mut bytes, &failed("build_failed"), child_pid, previous);
            assert!(bytes.is_empty());
        }
        let mut wrong_protocol = failed("build_failed"); wrong_protocol.protocol = 2;
        let mut ready_phase = failed("build_failed"); ready_phase.phase = StartupPhase::Ready;
        let mut with_port = failed("build_failed"); with_port.port = 64421;
        for record in [wrong_protocol, ready_phase, with_port] {
            let mut bytes = Vec::new();
            write_failed(&mut bytes, &record, 4242, 1);
            assert!(bytes.is_empty());
        }
        let mut ready = failed("");
        ready.kind = StartupKind::Ready;
        ready.phase = StartupPhase::Ready;
        ready.port = 64421;
        let mut phase = failed(""); phase.kind = StartupKind::Phase;
        let mut heartbeat = failed(""); heartbeat.kind = StartupKind::Heartbeat;
        for record in [ready, phase, heartbeat] {
            validate_startup_record(&record, 4242, 1).unwrap();
            let mut bytes = Vec::new();
            write_failed(&mut bytes, &record, 4242, 1);
            assert!(bytes.is_empty());
        }
    }

    #[test]
    fn unknown_empty_secret_or_prose_code_is_not_copied_into_observations() {
        for code in ["", "future_failure", "PRIVATE OS PASSWORD", "credential_vault_corrupt PRIVATE VALUE",
            "credential_vault_custodian_absent\nPRIVATE BEARER", &"PRIVATE".repeat(4096)] {
            let mut bytes = Vec::new();
            write_failed(&mut bytes, &failed(code), 4242, 1);
            assert!(bytes.is_empty());
        }
    }

    #[test]
    fn sink_failure_is_ignored_without_mutating_the_original_typed_failure() {
        struct BrokenSink(usize);
        impl Write for BrokenSink {
            fn write(&mut self, _: &[u8]) -> std::io::Result<usize> {
                self.0 += 1;
                Err(std::io::Error::new(std::io::ErrorKind::BrokenPipe, "private sink diagnostic"))
            }
            fn flush(&mut self) -> std::io::Result<()> { Ok(()) }
        }
        let record = failed("credential_vault_custodian_absent");
        let mut sink = BrokenSink(0);
        write_failed(&mut sink, &record, 4242, 1);
        assert_eq!(sink.0, 1);
        assert_eq!(record.code, "credential_vault_custodian_absent");
        assert_eq!(record.sequence, 2);
        validate_startup_record(&record, 4242, 1).unwrap();
    }
}
