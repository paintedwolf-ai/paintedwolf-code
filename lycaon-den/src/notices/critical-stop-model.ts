import type { CatastrophicDetail, HostInfo } from "../api/types.ts";
import { hostErrorText, type LycaonApiError } from "../api/http.ts";
import { API_CONTRACT_VERSION } from "../api/operations.generated.ts";
import { contractCompatible } from "../platform/connection/host-identity.ts";
import type { PreflightProbe, PreflightReport } from "../api/types.ts";
import type { HealthResponse } from "../platform/connection/backend.ts";
import type { EngineState } from "../platform/connection/engine-supervision.ts";
import { isBackendReachable } from "../platform/connection/sidecar-status.ts";
import type { SidecarStatus } from "../store/app-state-model.ts";
import {
  CLIENT_NOTICES,
  START_FAILURES,
  type ClientNoticeCopy,
  type SidecarStartFailure,
  type StartFailureRecovery,
} from "./client-notices.generated.ts";
import { formatBytes } from "../format/format-bytes.ts";
import { NOTICE_TIER } from "../api/vocab.generated.ts";

/** Start-failure recoveries are defined by the client-notice catalog; the rest by the stops below. */
export type CriticalStopRecovery =
  | StartFailureRecovery
  | "recheck"
  | "restore_snapshot"
  | "restore_backup"
  | "finish_restore"
  | "finish_fresh_start"
  | "retry_upgrade";

export type CriticalStopSpec = {
  code: string;
  title: string;
  message: string;
  /** Host-authored remedy. */
  detail?: string;
  /** Copy shown after a failed recovery attempt. */
  retryFailed?: string;
  recovery: CriticalStopRecovery;
  /**
   * A destructive reset the person may choose instead of the recovery, when
   * the vault's key is confirmed gone rather than merely unreachable.
   */
  resettable?: boolean;
  /** Host stop-screen report, when the readiness read reached us. */
  catastrophicDetail?: CatastrophicDetail;
  /** Selectable host failure evidence. */
  diagnostic?: string;
};

const CRITICAL_STOP_RECOVERY_LABEL: Readonly<Record<CriticalStopRecovery, string>> = {
  quit_desktop: "Quit app",
  reconnect: "Try again",
  recheck: "Check again",
  restore_snapshot: "Restore snapshot",
  restore_backup: "Restore from backup…",
  finish_restore: "Finish restore",
  finish_fresh_start: "Finish starting fresh",
  retry_upgrade: "Try again",
  reset_credential_vault: "Reset vault…",
};

export function criticalStopRecoveryLabel(
  recovery: CriticalStopRecovery,
): string {
  return CRITICAL_STOP_RECOVERY_LABEL[recovery];
}

/** Backend unreachable before host copy can load. */
export const OFFLINE_STOP_CODE = "offline";

/** A named start failure's stop code is the failure itself, which is also its catalog kind. */
function offlineCriticalStop(
  startFailure?: SidecarStartFailure | null,
  startDetail?: string | null,
): CriticalStopSpec {
  if (!startFailure) {
    const copy = CLIENT_NOTICES.offline;
    return {
      code: OFFLINE_STOP_CODE,
      title: copy.title,
      message: copy.message,
      retryFailed: copy.suggestedAction,
      recovery: "reconnect",
      diagnostic: startDetail?.trim() || undefined,
    };
  }
  const facts = START_FAILURES[startFailure];
  const copy = CLIENT_NOTICES[startFailure];
  return {
    code: startFailure,
    title: copy.title,
    message: copy.message,
    retryFailed: copy.suggestedAction,
    recovery: facts.recovery,
    ...(facts.resettable ? { resettable: true } : {}),
    diagnostic: facts.showDiagnostic === false ? undefined : startDetail?.trim() || undefined,
  };
}

/** The shell stopped restarting an engine that kept exiting or could not start again. */
export const ENGINE_STOPPED_STOP_CODE = "engine_stopped";

export function engineStoppedCriticalStop(
  engine: Extract<EngineState, { state: "stopped" }>,
): CriticalStopSpec {
  if (engine.restart_required) {
    return offlineCriticalStop("desktop_restart_required");
  }
  const copy = CLIENT_NOTICES.engine_stopped;
  const exited = `The engine ${engine.exit.description}.`;
  return {
    code: ENGINE_STOPPED_STOP_CODE,
    title: copy.title,
    message: copy.message,
    retryFailed: copy.suggestedAction,
    recovery: "reconnect",
    diagnostic: engine.failure ? `${exited} Restarting it failed: ${engine.failure}` : exited,
  };
}

/** Store this build cannot open — health.status === "recovery". */
export const STORE_INCOMPATIBLE_STOP_CODE = "store_incompatible";

/** Host serving a different major contract than this build. */
export const HOST_INCOMPATIBLE_STOP_CODE = "host_incompatible";

export type CriticalStopInput = {
  sidecarStatus: SidecarStatus;
  /** This window has already admitted a usable workspace. */
  offlineAvailable?: boolean;
  startFailure?: SidecarStartFailure | null;
  startDetail?: string | null;
  preflight?: PreflightReport;
  health?: HealthResponse | null;
  /** Host handshake, once read. */
  host?: HostInfo | null;
  /** The engine the shell supervises, when it launched one. */
  engine?: EngineState;
};

export function formatRecoverySnapshotAt(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString(undefined, {
    dateStyle: "medium",
    timeStyle: "short",
  });
}

function fillTime(template: string, time: string | undefined): string {
  if (!time) return template.replace(/\s*from \{time\}/g, "").replace("{time}", "");
  return template.replaceAll("{time}", time);
}

function storeIncompatibleCopy(
  health: HealthResponse,
  hasSnapshot: boolean,
): ClientNoticeCopy {
  if (health.recovery_reason === "schema_mismatch") {
    return hasSnapshot
      ? CLIENT_NOTICES.store_incompatible_schema
      : CLIENT_NOTICES.store_incompatible_schema_no_snapshot;
  }
  return hasSnapshot
    ? CLIENT_NOTICES.store_incompatible_integrity
    : CLIENT_NOTICES.store_incompatible_integrity_no_snapshot;
}

// Operational failures offer retry without implying that history is damaged.
function storageUnavailableCriticalStop(health: HealthResponse): CriticalStopSpec {
  const copy = health.recovery_reason === "storage_unavailable"
    ? CLIENT_NOTICES.store_storage_unavailable
    : health.recovery_space_needed_bytes === undefined
      ? CLIENT_NOTICES.store_storage_full
      : CLIENT_NOTICES.store_insufficient_space;
  return {
    code: STORE_INCOMPATIBLE_STOP_CODE,
    title: copy.title,
    message: copy.message
      .replace("{needed}", formatBytes(health.recovery_space_needed_bytes))
      .replace("{available}", formatBytes(health.recovery_space_available_bytes) || "0 B"),
    retryFailed: copy.suggestedAction,
    recovery: "retry_upgrade",
    diagnostic: health.recovery_detail?.trim() || undefined,
  };
}

export function storeIncompatibleCriticalStop(
  health: HealthResponse,
): CriticalStopSpec {
  if (health.recovery_reason === "insufficient_space" || health.recovery_reason === "storage_unavailable") {
    return storageUnavailableCriticalStop(health);
  }
  const at = health.recovery_snapshot_at?.trim();
  const time = at ? formatRecoverySnapshotAt(at) : undefined;
  const hasSnapshot = health.recovery_snapshot_available === true && Boolean(at);
  const copy = storeIncompatibleCopy(health, hasSnapshot);

  return {
    code: STORE_INCOMPATIBLE_STOP_CODE,
    title: copy.title,
    message: fillTime(copy.message, hasSnapshot ? time : undefined),
    retryFailed: CLIENT_NOTICES.store_incompatible_restore_failed.message,
    recovery: hasSnapshot ? "restore_snapshot" : "restore_backup",
    diagnostic: health.recovery_detail?.trim() || undefined,
  };
}

export function storeIncompatibleRestartCriticalStop(): CriticalStopSpec {
  const copy = CLIENT_NOTICES.store_incompatible_restart;
  return {
    code: STORE_INCOMPATIBLE_STOP_CODE,
    title: copy.title,
    message: copy.message,
    retryFailed: copy.suggestedAction,
    recovery: "finish_restore",
  };
}

export function storeIncompatibleFreshRestartCriticalStop(): CriticalStopSpec {
  const copy = CLIENT_NOTICES.store_incompatible_fresh_restart;
  return {
    code: STORE_INCOMPATIBLE_STOP_CODE,
    title: copy.title,
    message: copy.message,
    retryFailed: copy.suggestedAction,
    recovery: "finish_fresh_start",
  };
}

/** The host's reason why the snapshot cannot be restored, with a backup as the way on. */
export function snapshotUnusableCriticalStop(refused: LycaonApiError): CriticalStopSpec {
  return {
    code: STORE_INCOMPATIBLE_STOP_CODE,
    title: refused.title ?? CLIENT_NOTICES.store_incompatible_restore_failed.title,
    message: hostErrorText(refused),
    retryFailed: CLIENT_NOTICES.store_incompatible_restore_failed.message,
    recovery: "restore_backup",
  };
}

export function hostIncompatibleCriticalStop(host: HostInfo): CriticalStopSpec {
  const copy = CLIENT_NOTICES.host_incompatible;
  return {
    code: HOST_INCOMPATIBLE_STOP_CODE,
    title: copy.title,
    message: copy.message,
    retryFailed: copy.suggestedAction,
    recovery: "reconnect",
    diagnostic: `Engine contract ${host.contract_version}; this app expects ${API_CONTRACT_VERSION}.`,
  };
}

export function resolveCriticalStop(
  input: CriticalStopInput,
): CriticalStopSpec | undefined {
  // Only a person's retry starts an engine the shell stopped restarting,
  // so this stops even a window that already admitted a workspace.
  if (input.engine?.state === "stopped") {
    return engineStoppedCriticalStop(input.engine);
  }
  if (!isBackendReachable(input.sidecarStatus) && (!input.offlineAvailable || input.startFailure)) {
    return offlineCriticalStop(input.startFailure, input.startDetail);
  }

  if (input.health?.status === "recovery") {
    return storeIncompatibleCriticalStop(input.health);
  }

  if (input.host && !contractCompatible(input.host.contract_version)) {
    return hostIncompatibleCriticalStop(input.host);
  }

  const stopping = firstCatastrophicProbe(input.preflight);
  if (!stopping) return undefined;

  // Use the probe id when catalog copy has no label.
  return {
    code: stopping.code ?? stopping.id,
    title: stopping.title ?? stopping.id,
    message: stopping.message ?? "",
    detail: stopping.suggested_action,
    retryFailed: CLIENT_NOTICES.readiness_recheck_failed.message,
    recovery: "recheck",
    catastrophicDetail: stopping.catastrophic_detail,
  };
}

function firstCatastrophicProbe(
  report: PreflightReport | undefined,
): PreflightProbe | undefined {
  return report?.probes.find((probe) => probe.tier === NOTICE_TIER.CATASTROPHIC);
}
