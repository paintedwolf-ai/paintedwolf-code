import { RecoveryUpdates } from "./update/RecoveryUpdates.tsx";
import { Show, createMemo, createSignal, onCleanup } from "solid-js";
import type { Accessor } from "solid-js";
import type { JSX } from "@solidjs/web";
import { LycaonApiError } from "../api/http.ts";
import {
  criticalStopRecoveryLabel,
  HOST_INCOMPATIBLE_STOP_CODE,
  resolveCriticalStop,
  STORE_INCOMPATIBLE_STOP_CODE,
  storeIncompatibleFreshRestartCriticalStop,
  snapshotUnusableCriticalStop,
  storeIncompatibleRestartCriticalStop,
  type CriticalStopRecovery,
  type CriticalStopSpec,
} from "../notices/critical-stop-model.ts";
import {
  connectAppBackend,
  getLycaonClient,
  restartAppBackend,
} from "../platform/connection/app-connection.ts";
import { preflightReport } from "../platform/persistence/preflight-report.ts";
import { refreshPreflight } from "../platform/persistence/preflight-store.ts";
import {
  getBackendConnection,
  lastSidecarStartDetail,
  lastSidecarStartFailure,
  resetCredentialVault,
  quitDesktopForRestart,
} from "../platform/connection/backend.ts";
import { engineState } from "../platform/connection/engine-supervision.ts";
import { lastSeenHealth } from "../platform/connection/health.ts";
import { hostIdentity, incompatibleHost } from "../platform/connection/host-identity.ts";
import { saveReportBundle } from "../report-a-bug/report-a-bug.ts";
import { runRestoreBackup } from "../settings/storage/data-backup-actions.ts";
import { DATA_SETTINGS_COPY } from "../settings/storage/data-settings-copy.ts";
import { confirmDestructive } from "../platform/interaction/confirm-dialog.ts";
import { saveStartupDiagnosticsBundle } from "../settings/system/diagnostics-export.ts";
import type { AppStore } from "../store/app-state-model.ts";
import { CriticalStop } from "./CriticalStop.tsx";
import { ShowLatest } from "./primitives/ShowLatest.tsx";
import { stopFactsLine } from "../platform/stop-facts.ts";
import { WindowHost } from "./shell/WindowHost.tsx";
import { DenButton } from "./primitives/DenButton.tsx";
import { backupProgressMessage, type BackupTransferProgress } from "../platform/persistence/backup-transfer.ts";
import { API_ERROR_CODE } from "../api/vocab.generated.ts";
import { isApiErrorCodeRecoverySnapshotUnusable } from "../api/vocab-groups.generated.ts";

const CRITICAL_STOP_RECOVERY = {
  FINISH_FRESH_START: "finish_fresh_start",
  FINISH_RESTORE: "finish_restore",
  QUIT_DESKTOP: "quit_desktop",
  RECHECK: "recheck",
  RECONNECT: "reconnect",
  RESET_CREDENTIAL_VAULT: "reset_credential_vault",
  RESTORE_BACKUP: "restore_backup",
  RESTORE_SNAPSHOT: "restore_snapshot",
  RETRY_UPGRADE: "retry_upgrade",
} as const satisfies Record<string, CriticalStopRecovery>;

export type CriticalStopHandle = {
  spec: Accessor<CriticalStopSpec | undefined>;
  view: () => JSX.Element;
};

type DiagnosticsSource = "startup" | "live";

export function createCriticalStop(appStore: AppStore): CriticalStopHandle {
  const facts = () => ({
    sidecarStatus: appStore.state.sidecarStatus,
    startFailure: lastSidecarStartFailure(),
    startDetail: lastSidecarStartDetail(),
    preflight: preflightReport(),
    health: lastSeenHealth(),
    host: hostIdentity(),
    engine: engineState(),
  });
  const offlineAvailable = createMemo<boolean>((admitted) => {
    if (admitted) return true;
    const current = facts();
    return current.sidecarStatus === "connected" && current.health?.status === "ok" &&
      resolveCriticalStop(current) === undefined;
  });
  const live = (): CriticalStopSpec | undefined =>
    resolveCriticalStop({ ...facts(), offlineAvailable: offlineAvailable() });

  const [attemptInFlight, setAttemptInFlight] = createSignal(false);
  const [restoreProgress, setRestoreProgress] = createSignal<BackupTransferProgress>();
  let restoreTransfer: AbortController | undefined;
  onCleanup(() => restoreTransfer?.abort());
  const [freshStartInFlight, setFreshStartInFlight] = createSignal(false);
  const [vaultResetInFlight, setVaultResetInFlight] = createSignal(false);
  const [restoreOutcome, setRestoreOutcome] = createSignal<
    CriticalStopSpec | undefined
  >();
  let pinned: CriticalStopSpec | undefined;

  const spec = (): CriticalStopSpec | undefined => {
    const outcome = restoreOutcome();
    if (outcome) return outcome;
    const next = live();
    if (attemptInFlight() || freshStartInFlight()) return pinned ?? next;
    pinned = next;
    return next;
  };

  const [attemptError, setAttemptError] = createSignal<string | undefined>();

  const recoveryInFlightLabel = (recovery: CriticalStopRecovery): string => {
    switch (recovery) {
      case CRITICAL_STOP_RECOVERY.QUIT_DESKTOP:
        return "Quitting…";
      case CRITICAL_STOP_RECOVERY.RECONNECT:
      case CRITICAL_STOP_RECOVERY.RECHECK:
        return "Checking…";
      case CRITICAL_STOP_RECOVERY.RESTORE_SNAPSHOT:
      case CRITICAL_STOP_RECOVERY.RESTORE_BACKUP:
        return "Restoring…";
      case CRITICAL_STOP_RECOVERY.FINISH_RESTORE:
        return "Finishing…";
      case CRITICAL_STOP_RECOVERY.FINISH_FRESH_START:
        return "Starting fresh…";
      case CRITICAL_STOP_RECOVERY.RETRY_UPGRADE:
        return "Updating…";
      case CRITICAL_STOP_RECOVERY.RESET_CREDENTIAL_VAULT:
        return "Resetting…";
    }
  };

  const resetVault = async (stop: CriticalStopSpec): Promise<void> => {
    const confirmed = await confirmDestructive({
      title: "Reset credential vault?",
      message:
        "This permanently removes every saved provider key, MCP token, and managed secret from this device. Projects and conversation history are not deleted.",
      okLabel: "Reset vault",
      cancelLabel: "Cancel",
    });
    if (!confirmed) return;
    pinned = stop;
    setAttemptError(undefined);
    setVaultResetInFlight(true);
    try {
      await resetCredentialVault();
      await connectAppBackend(appStore).catch(() => undefined);
    } catch {
      setAttemptError(stop.retryFailed);
    } finally {
      setVaultResetInFlight(false);
    }
  };

  const attempt = (stop: CriticalStopSpec): void => {
    if (stop.recovery === CRITICAL_STOP_RECOVERY.QUIT_DESKTOP) {
      void quitDesktopForRestart().catch(() => setAttemptError(stop.retryFailed));
      return;
    }
    if (stop.recovery === CRITICAL_STOP_RECOVERY.RESET_CREDENTIAL_VAULT) {
      void resetVault(stop);
      return;
    }
    setAttemptError(undefined);
    setAttemptInFlight(true);
    const done = (error?: string) => {
      setAttemptError(error);
      setAttemptInFlight(false);
    };
    const restartStagedOperation = async (
      restartStop: CriticalStopSpec,
    ): Promise<void> => {
      setRestoreOutcome(restartStop);
      try {
        await restartAppBackend();
        if (lastSeenHealth()?.status !== "ok") {
          done(restartStop.retryFailed);
          return;
        }
        setRestoreOutcome(undefined);
        done();
      } catch {
        done(restartStop.retryFailed);
      }
    };
    if (stop.recovery === CRITICAL_STOP_RECOVERY.RECONNECT) {
      void connectAppBackend(appStore, { reportFailure: true }).then(
        () =>
          done(
            stop.code === HOST_INCOMPATIBLE_STOP_CODE && incompatibleHost()
              ? stop.retryFailed
              : undefined,
          ),
        () => done(stop.retryFailed),
      );
      return;
    }
    if (stop.recovery === CRITICAL_STOP_RECOVERY.RESTORE_SNAPSHOT) {
      const client = getLycaonClient();
      if (!client) {
        done(stop.retryFailed);
        return;
      }
      void client
        .restoreRecoverySnapshot()
        .then(() => restartStagedOperation(storeIncompatibleRestartCriticalStop()))
        .catch((err: unknown) => {
          if (err instanceof LycaonApiError && isApiErrorCodeRecoverySnapshotUnusable(err.code)) {
            setRestoreOutcome(snapshotUnusableCriticalStop(err));
            done();
            return;
          }
          if (err instanceof LycaonApiError && err.code === API_ERROR_CODE.BACKUP_RESTORE_PENDING) {
            // An existing pending marker means the snapshot is already staged.
            void restartStagedOperation(storeIncompatibleRestartCriticalStop());
            return;
          }
          done(stop.retryFailed);
        });
      return;
    }
    if (stop.recovery === CRITICAL_STOP_RECOVERY.RESTORE_BACKUP) {
      const client = getLycaonClient();
      if (!client) {
        done(stop.retryFailed);
        return;
      }
      restoreTransfer = new AbortController();
      // The recovery engine serves no handshake; Den only reaches it on this device.
      void runRestoreBackup(client, { signal: restoreTransfer.signal, onProgress: setRestoreProgress, sharedDevice: true }).then(
        (result) => {
          setRestoreProgress(undefined);
          restoreTransfer = undefined;
          if (result.kind === "cancelled") {
            done();
            return;
          }
          if (result.kind === "failed") {
            done(result.detail);
            return;
          }
          void restartStagedOperation(storeIncompatibleRestartCriticalStop());
        },
        () => { setRestoreProgress(undefined); restoreTransfer = undefined; done(stop.retryFailed); },
      );
      return;
    }
    if (
      stop.recovery === CRITICAL_STOP_RECOVERY.FINISH_RESTORE ||
      stop.recovery === CRITICAL_STOP_RECOVERY.FINISH_FRESH_START ||
      stop.recovery === CRITICAL_STOP_RECOVERY.RETRY_UPGRADE
    ) {
      void restartAppBackend().then(
        () => {
          if (lastSeenHealth()?.status !== "ok") {
            done(stop.retryFailed);
            return;
          }
          setRestoreOutcome(undefined);
          done();
        },
        () => done(stop.retryFailed),
      );
      return;
    }
    void refreshPreflight().then((outcome) =>
      done(outcome === "refreshed" ? undefined : stop.retryFailed)
    );
  };

  const startFresh = async (stop: CriticalStopSpec): Promise<void> => {
    const confirmed = await confirmDestructive({
      title: DATA_SETTINGS_COPY.startFreshConfirmTitle,
      message: DATA_SETTINGS_COPY.startFreshConfirm,
      okLabel: DATA_SETTINGS_COPY.startFreshConfirmOk,
      cancelLabel: DATA_SETTINGS_COPY.cancel,
    });
    if (!confirmed) return;
    const client = getLycaonClient();
    if (!client) {
      setAttemptError(DATA_SETTINGS_COPY.startFreshFailed);
      return;
    }
    pinned = stop;
    setAttemptError(undefined);
    setFreshStartInFlight(true);
    try {
      try {
        await client.resetStore();
      } catch (err) {
        // An existing pending marker means the fresh start is already staged.
        if (
          !(
            err instanceof LycaonApiError &&
            err.code === API_ERROR_CODE.BACKUP_RESTORE_PENDING
          )
        ) {
          throw err;
        }
      }
      const restartStop = storeIncompatibleFreshRestartCriticalStop();
      setRestoreOutcome(restartStop);
      try {
        await restartAppBackend();
        if (lastSeenHealth()?.status !== "ok") {
          setAttemptError(restartStop.retryFailed);
          return;
        }
        setRestoreOutcome(undefined);
      } catch {
        setAttemptError(restartStop.retryFailed);
      }
    } catch {
      setAttemptError(DATA_SETTINGS_COPY.startFreshFailed);
    } finally {
      setFreshStartInFlight(false);
    }
  };

  const [saving, setSaving] = createSignal(false);
  const [saveStatus, setSaveStatus] = createSignal<string | undefined>();

  const saveBundle = async (source: DiagnosticsSource): Promise<void> => {
    setSaving(true);
    setSaveStatus(undefined);
    try {
      const step = source === "startup"
        ? await saveStartupDiagnosticsBundle()
        : await saveReportBundle(getBackendConnection());
      if (step.kind === "saved") {
        setSaveStatus(`Saved to ${step.path}.`);
        return;
      }
      setSaveStatus(
        step.kind === "explain"
          ? step.error
          : step.kind === "failed"
            ? step.detail
            : undefined,
      );
    } finally {
      setSaving(false);
    }
  };

  const view = (): JSX.Element => (
    <WindowHost testId="critical-stop-host">
      <ShowLatest when={spec()}>
        {(stop) => (
          <CriticalStop
            code={stop().code}
            title={stop().title}
            message={
              attemptError()
                ? `${stop().message} ${attemptError()}`
                : stop().message
            }
            detail={stop().detail}
            children={<>
              <Show when={restoreProgress()} keyed>{(progress) => <div>
                <p role="status">{backupProgressMessage(progress)}</p>
                <Show when={progress.cancellable}><DenButton variant="secondary" onClick={() => restoreTransfer?.abort()}>Cancel transfer</DenButton></Show>
              </div>}</Show>
              <RecoveryUpdates /></>}
            primaryAction={{
              label: attemptInFlight() || vaultResetInFlight()
                ? recoveryInFlightLabel(stop().recovery)
                : criticalStopRecoveryLabel(stop().recovery),
              disabled:
                attemptInFlight() || freshStartInFlight() || vaultResetInFlight(),
              onClick: () => attempt(stop()),
            }}
            secondaryAction={
              stop().resettable
                ? { label: vaultResetInFlight() ? "Resetting…" : "Reset vault…", disabled: attemptInFlight() || vaultResetInFlight(), onClick: () => resetVault(stop()) }
                : (stop().recovery === CRITICAL_STOP_RECOVERY.RESTORE_SNAPSHOT ||
                stop().recovery === CRITICAL_STOP_RECOVERY.RESTORE_BACKUP)
                ? {
                    label: freshStartInFlight()
                      ? DATA_SETTINGS_COPY.startingFresh
                      : DATA_SETTINGS_COPY.startFresh,
                    disabled: attemptInFlight() || freshStartInFlight(),
                    onClick: () => startFresh(stop()),
                  }
                : (stop().recovery === CRITICAL_STOP_RECOVERY.RECONNECT ||
                      (stop().recovery === CRITICAL_STOP_RECOVERY.RECHECK &&
                        stop().code !== STORE_INCOMPATIBLE_STOP_CODE))
                  ? {
                      label: saving() ? "Saving…" : "Save report bundle…",
                      disabled: saving(),
                      onClick: () =>
                        saveBundle(
                          stop().recovery === CRITICAL_STOP_RECOVERY.RECONNECT ? "startup" : "live",
                        ),
                    }
                  : undefined
            }
            facts={stopFactsLine(stop().catastrophicDetail, lastSeenHealth())}
            diagnostic={stop().diagnostic}
            status={saveStatus()}
          />
        )}
      </ShowLatest>
    </WindowHost>
  );

  return { spec, view };
}
