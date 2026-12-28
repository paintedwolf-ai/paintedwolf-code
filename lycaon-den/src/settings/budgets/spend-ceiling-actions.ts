import type { LycaonClient } from "../../api/client.ts";
import type { SettingsLimitsResponse } from "../../api/types.ts";
import { NANO_PER_USD } from "../../cost/nano-usd.ts";
import { raisedSpendCeilingUsd } from "./spend-ceiling-readout.ts";

export type SpendCeilingUpdate = {
  scope: "global" | "project";
  limits: SettingsLimitsResponse;
};

export type CommittedGlobalSpendCeiling = {
  projectId: string;
  limits: SettingsLimitsResponse;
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
  /** Reconcile a previously committed global raise for this project without compounding. */
  committedGlobal?: CommittedGlobalSpendCeiling;
  /** Called immediately after the global raise commits, before project reconciliation. */
  onGlobalCommitted?: (committed: CommittedGlobalSpendCeiling) => void;
};

async function reconcileProjectSpendCeiling(
  client: LycaonClient,
  projectId: string,
  spentUsd: number,
  globalLimits: SettingsLimitsResponse,
): Promise<void> {
  // An explicit project ceiling can remain exhausted after the device limit rises.
  const effective = await client.getLimitsSettings(projectId);
  const effectiveCeiling = (effective.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
  const globalLimitUsd = (globalLimits.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
  if (effective.spend_ceiling_enabled && effectiveCeiling > 0 && effectiveCeiling <= spentUsd) {
    await client.updateLimitsSettings(
      {
        spend_ceiling_enabled: true,
        session_spend_ceiling_nano_usd: Math.round(Math.min(
          raisedSpendCeilingUsd(effectiveCeiling, spentUsd),
          globalLimitUsd,
        ) * NANO_PER_USD),
      },
      projectId,
    );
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
    const currentGlobal = await client.getLimitsSettings();
    const currentGlobalNano = currentGlobal.session_spend_ceiling_nano_usd ?? 0;
    const currentGlobalEnabled = currentGlobal.spend_ceiling_enabled === true;
    const spentNano = Math.round(spentUsd * NANO_PER_USD);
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
    await reconcileProjectSpendCeiling(client, projectId, spentUsd, currentGlobal);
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
      return {
        scope: "project",
        limits: await client.updateLimitsSettings(
          {
            spend_ceiling_enabled: true,
            session_spend_ceiling_nano_usd: Math.round(next * NANO_PER_USD),
          },
          projectId,
        ),
      };
    }
  }

  const current = (global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
  const targetNanoUsd = Math.round(raisedSpendCeilingUsd(current, spentUsd) * NANO_PER_USD);
  const limits = await client.updateLimitsSettings(
    {
      spend_ceiling_enabled: true,
      session_spend_ceiling_nano_usd: targetNanoUsd,
    },
  );
  options?.onGlobalCommitted?.({ projectId, limits, targetNanoUsd });
  await reconcileProjectSpendCeiling(client, projectId, spentUsd, limits);
  return { scope: "global", limits };
}
