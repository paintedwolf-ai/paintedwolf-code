import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { SettingsLimitsResponse } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { NANO_PER_USD } from "../../cost/nano-usd.ts";
import { raisedSpendCeilingUsd } from "./spend-ceiling-readout.ts";

export type SpendCeilingUpdate = {
  scope: "global" | "project";
  limits: SettingsLimitsResponse;
};

export type CommittedGlobalSpendCeiling = {
  scope?: "global" | "project";
  projectId: string;
  limits?: SettingsLimitsResponse;
  previousGlobalNanoUsd?: number;
  previousProjectNanoUsd?: number;
  previousProjectEnabled?: boolean;
  targetNanoUsd: number;
};

/** Raised when a committed global ceiling can no longer be reconciled safely. */
export class SpendCeilingReconcileError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "SpendCeilingReconcileError";
  }
}

export type RaiseSpendCeilingOptions = {
  /** Reconcile a previously attempted or committed global raise for this project without compounding. */
  committedGlobal?: CommittedGlobalSpendCeiling;
  /** Called immediately before the global write is sent, so lost responses can be reconciled. */
  onGlobalAttempt?: (pending: CommittedGlobalSpendCeiling) => void;
  /** Called immediately after the global raise commits, before project reconciliation. */
  onGlobalCommitted?: (committed: CommittedGlobalSpendCeiling) => void;
  /** Called when the global write fails with a definite non-committing refusal. */
  onGlobalRejected?: (pending: CommittedGlobalSpendCeiling) => void;
};

const DEFINITE_WRITE_REFUSAL_CODES = new Set<string>([
  API_ERROR_CODE.INVALID_JSON,
  API_ERROR_CODE.INVALID_REQUEST,
  API_ERROR_CODE.UNAUTHORIZED,
  API_ERROR_CODE.FORBIDDEN,
  API_ERROR_CODE.METHOD_NOT_ALLOWED,
  API_ERROR_CODE.UNSUPPORTED_MEDIA_TYPE,
  API_ERROR_CODE.BODY_TOO_LARGE,
  API_ERROR_CODE.PROJECT_SETTINGS_NEED_REPAIR,
  API_ERROR_CODE.PROJECT_FIELDS_FORBIDDEN,
]);

function isDefiniteWriteRefusal(error: unknown): boolean {
  return error instanceof LycaonApiError && DEFINITE_WRITE_REFUSAL_CODES.has(error.code);
}

async function reconcileProjectSpendCeiling(
  client: LycaonClient,
  projectId: string,
  spentUsd: number,
  globalLimits: SettingsLimitsResponse,
  pending: CommittedGlobalSpendCeiling,
): Promise<void> {
  // An explicit project ceiling can remain exhausted or equal to the prior ceiling after the device limit rises.
  const effective = await client.getLimitsSettings(projectId);
  const effectiveNano = effective.session_spend_ceiling_nano_usd ?? 0;
  const effectiveCeiling = effectiveNano / NANO_PER_USD;
  const globalLimitUsd = (globalLimits.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
  const intendedTargetUsd = pending.targetNanoUsd / NANO_PER_USD;
  const maxAllowedProjectUsd = Math.min(globalLimitUsd, intendedTargetUsd);
  const priorFloorNano =
    pending.previousProjectEnabled && (pending.previousProjectNanoUsd ?? 0) > 0
      ? pending.previousProjectNanoUsd ?? 0
      : pending.previousGlobalNanoUsd ?? 0;

  if (
    effective.spend_ceiling_enabled &&
    effectiveNano > 0 &&
    priorFloorNano > 0 &&
    effectiveNano < priorFloorNano
  ) {
    throw new SpendCeilingReconcileError(
      "Project spend ceiling was tightened before reconciliation completed.",
    );
  }

  const exhausted = effective.spend_ceiling_enabled && effectiveCeiling > 0 && effectiveCeiling <= spentUsd;
  const previouslyEqualOverlay =
    effective.spend_ceiling_enabled &&
    effectiveNano > 0 &&
    pending.previousProjectEnabled === true &&
    (pending.previousProjectNanoUsd ?? 0) > 0 &&
    effectiveNano === pending.previousProjectNanoUsd &&
    effectiveNano < pending.targetNanoUsd;

  if (exhausted || previouslyEqualOverlay) {
    const nextProjectUsd = Math.min(
      raisedSpendCeilingUsd(effectiveCeiling, spentUsd),
      maxAllowedProjectUsd,
    );
    if (nextProjectUsd > effectiveCeiling) {
      await client.updateLimitsSettings(
        {
          spend_ceiling_enabled: true,
          session_spend_ceiling_nano_usd: Math.round(nextProjectUsd * NANO_PER_USD),
        },
        projectId,
      );
    }
  }
}

/** Raises the guardrail that constrains the session, or reconciles a committed global raise. */
export async function raiseEffectiveSpendCeiling(
  client: LycaonClient,
  projectId: string,
  spentUsd: number,
  options?: RaiseSpendCeilingOptions,
): Promise<SpendCeilingUpdate> {
  const committed = options?.committedGlobal;
  if (committed && committed.projectId === projectId) {
    const spentNano = Math.round(spentUsd * NANO_PER_USD);
    if (committed.scope === "project") {
      const currentProject = await client.getLimitsSettings(projectId);
      const currentProjectNano = currentProject.session_spend_ceiling_nano_usd ?? 0;
      const currentProjectEnabled = currentProject.spend_ceiling_enabled === true;
      if (!currentProjectEnabled || currentProjectNano < committed.targetNanoUsd) {
        throw new SpendCeilingReconcileError(
          "Project spend ceiling changed before reconciliation completed.",
        );
      }
      if (committed.targetNanoUsd <= spentNano) {
        throw new SpendCeilingReconcileError(
          "Session spend reached the committed ceiling before reconciliation completed.",
        );
      }
      return { scope: "project", limits: currentProject };
    }
    const currentGlobal = await client.getLimitsSettings();
    const currentGlobalNano = currentGlobal.session_spend_ceiling_nano_usd ?? 0;
    const currentGlobalEnabled = currentGlobal.spend_ceiling_enabled === true;
    if (!currentGlobalEnabled || currentGlobalNano < committed.targetNanoUsd) {
      throw new SpendCeilingReconcileError(
        "Global spend ceiling changed before reconciliation completed.",
      );
    }
    if (committed.targetNanoUsd <= spentNano) {
      throw new SpendCeilingReconcileError(
        "Session spend reached the committed ceiling before reconciliation completed.",
      );
    }
    await reconcileProjectSpendCeiling(client, projectId, spentUsd, currentGlobal, committed);
    return { scope: "global", limits: currentGlobal };
  }

  const global = await client.getLimitsSettings();
  const project = await client.getLimitsSettings(projectId);
  const globalCeiling = (global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
  const globalArmed = global.spend_ceiling_enabled === true && globalCeiling > 0;
  const projectCeiling = (project.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
  const projectCeilingIsEffective =
    project.spend_ceiling_enabled === true &&
    projectCeiling > 0 &&
    (!globalArmed || projectCeiling < globalCeiling);

  if (projectCeilingIsEffective && (!globalArmed || spentUsd < globalCeiling)) {
    const raised = raisedSpendCeilingUsd(projectCeiling, spentUsd);
    const next = globalArmed ? Math.min(raised, globalCeiling) : raised;
    if (next > spentUsd) {
      const targetNanoUsd = Math.round(next * NANO_PER_USD);
      const pendingProject: CommittedGlobalSpendCeiling = {
        scope: "project",
        projectId,
        previousGlobalNanoUsd: global.session_spend_ceiling_nano_usd ?? 0,
        previousProjectNanoUsd: project.session_spend_ceiling_nano_usd ?? 0,
        previousProjectEnabled: true,
        targetNanoUsd,
      };
      options?.onGlobalAttempt?.(pendingProject);
      let limits: SettingsLimitsResponse;
      try {
        limits = await client.updateLimitsSettings(
          {
            spend_ceiling_enabled: true,
            session_spend_ceiling_nano_usd: targetNanoUsd,
          },
          projectId,
        );
      } catch (error) {
        if (isDefiniteWriteRefusal(error)) {
          options?.onGlobalRejected?.(pendingProject);
        }
        throw error;
      }
      options?.onGlobalCommitted?.({ ...pendingProject, limits });
      return { scope: "project", limits };
    }
  }

  const previousGlobalNanoUsd = global.session_spend_ceiling_nano_usd ?? 0;
  const current = previousGlobalNanoUsd / NANO_PER_USD;
  const targetNanoUsd = Math.round(raisedSpendCeilingUsd(current, spentUsd) * NANO_PER_USD);
  const pending: CommittedGlobalSpendCeiling = {
    projectId,
    previousGlobalNanoUsd,
    previousProjectNanoUsd: project.session_spend_ceiling_nano_usd ?? 0,
    previousProjectEnabled: project.spend_ceiling_enabled === true,
    targetNanoUsd,
  };
  options?.onGlobalAttempt?.(pending);
  let limits: SettingsLimitsResponse;
  try {
    limits = await client.updateLimitsSettings(
      {
        spend_ceiling_enabled: true,
        session_spend_ceiling_nano_usd: targetNanoUsd,
      },
    );
  } catch (error) {
    if (isDefiniteWriteRefusal(error)) {
      options?.onGlobalRejected?.(pending);
    }
    throw error;
  }
  const committedGlobal: CommittedGlobalSpendCeiling = { ...pending, limits };
  options?.onGlobalCommitted?.(committedGlobal);
  await reconcileProjectSpendCeiling(client, projectId, spentUsd, limits, committedGlobal);
  return { scope: "global", limits };
}
