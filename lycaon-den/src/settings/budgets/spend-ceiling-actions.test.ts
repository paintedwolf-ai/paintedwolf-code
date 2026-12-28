import { describe, expect, it, vi } from "vitest";
import type { SettingsLimitsResponse } from "../../api/types.ts";
import { NANO_PER_USD } from "../../cost/nano-usd.ts";
import {
  raiseEffectiveSpendCeiling,
  SpendCeilingReconcileError,
  type CommittedGlobalSpendCeiling,
} from "./spend-ceiling-actions.ts";

function limits(ceiling: number): SettingsLimitsResponse {
  return {
    scope: "global", max_iterations: 500, overlay_promote_max_iterations: 150,
    max_tool_result_bytes: 0, coordinator_loop: true, max_coordinator_loop_cycles: 0,
    llm_turn_timeout_ms: 60000, coordinator_host_turn_timeout_ms: 60000,
    coordinator_max_sleep_ms: 60000, await_parent_workers_timeout_ms: 60000,
    session_spend_ceiling_nano_usd: ceiling * NANO_PER_USD, spend_warning_ratio: 0.8,
    spend_ceiling_enabled: true, spend_soft_stop: true, merged_from: ["bundled"],
  };
}

describe("raiseEffectiveSpendCeiling", () => {
  it.each([
    { name: "a lower project ceiling", global: 10, project: 5, spent: 5, scopes: ["project"] },
    { name: "both ceilings exceeded", global: 5, project: 2, spent: 6, scopes: ["global", "project"] },
    { name: "an explicit project ceiling equal to the device ceiling", global: 5, project: 5, spent: 6, scopes: ["global", "project"] },
    { name: "an inherited device ceiling", global: 5, project: null, spent: 6, scopes: ["global"] },
  ])("leaves room to continue with $name", async (scenario) => {
    let global = limits(scenario.global);
    let projectCeiling = scenario.project;
    const effective = () => ({
      ...global,
      scope: "project" as const,
      session_spend_ceiling_nano_usd: Math.min(global.session_spend_ceiling_nano_usd ?? 0, projectCeiling != null ? projectCeiling * NANO_PER_USD : Infinity),
    });
    const getLimitsSettings = vi.fn(async (projectId?: string) => projectId ? effective() : global);
    const updateLimitsSettings = vi.fn(async (body: { session_spend_ceiling_nano_usd: number }, projectId?: string) => {
      if (!projectId) global = { ...global, ...body };
      else projectCeiling = body.session_spend_ceiling_nano_usd < (global.session_spend_ceiling_nano_usd ?? 0)
        ? body.session_spend_ceiling_nano_usd / NANO_PER_USD : null;
      return projectId ? effective() : global;
    });

    await raiseEffectiveSpendCeiling({ getLimitsSettings, updateLimitsSettings } as never, "project-1", scenario.spent);

    expect((effective().session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD).toBeGreaterThan(scenario.spent);
    for (const [body] of updateLimitsSettings.mock.calls) {
      expect(Object.keys(body).sort()).toEqual(["session_spend_ceiling_nano_usd", "spend_ceiling_enabled"]);
    }
    expect(updateLimitsSettings.mock.calls.map(([, projectId]) => projectId ? "project" : "global")).toEqual(scenario.scopes);
  });

  it("raises a lower project guardrail without weakening the device guardrail", async () => {
    const global = limits(10);
    const project = { ...limits(5), scope: "project" as const, merged_from: ["bundled", "global", "project"] };
    const getLimitsSettings = vi.fn()
      .mockResolvedValueOnce(global)
      .mockResolvedValueOnce(project);
    const updateLimitsSettings = vi.fn().mockResolvedValue({ ...project, session_spend_ceiling_nano_usd: 10 * NANO_PER_USD });

    const update = await raiseEffectiveSpendCeiling(
      { getLimitsSettings, updateLimitsSettings } as never,
      "project-1",
      4.5,
    );

    expect(update.scope).toBe("project");
    expect(updateLimitsSettings).toHaveBeenCalledWith(
      { spend_ceiling_enabled: true, session_spend_ceiling_nano_usd: 10 * NANO_PER_USD },
      "project-1",
    );
  });

  it("raises a fresh global ceiling even when globalCeiling > spentUsd (under-cap proactive raise)", async () => {
    let global = limits(5);
    const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
    const getLimitsSettings = vi.fn(async (projectId?: string) =>
      projectId ? { ...global, scope: "project" as const } : global,
    );
    const updateLimitsSettings = vi.fn(async (body: { session_spend_ceiling_nano_usd: number }, projectId?: string) => {
      const usd = body.session_spend_ceiling_nano_usd / NANO_PER_USD;
      writes.push({ scope: projectId ? "project" : "global", usd });
      if (!projectId) global = { ...global, ...body };
      return projectId ? { ...global, scope: "project" as const } : global;
    });

    const update = await raiseEffectiveSpendCeiling(
      { getLimitsSettings, updateLimitsSettings } as never,
      "project-1",
      4.25,
    );

    expect(update.scope).toBe("global");
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);
  });

  it("reconciles a committed global raise without compounding, and rejects mismatched project scope", async () => {
    let global = limits(5);
    let projectOverlay: number | null = 5;
    let failFirstPostWriteProjectRead = true;
    let failNextProjectRead = false;
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const effective = () => ({
      ...global,
      scope: "project" as const,
      session_spend_ceiling_nano_usd: Math.min(
        global.session_spend_ceiling_nano_usd ?? 0,
        projectOverlay != null ? projectOverlay * NANO_PER_USD : Infinity,
      ),
    });
    const getLimitsSettings = vi.fn(async (projectId?: string) => {
      if (projectId && failNextProjectRead) {
        failNextProjectRead = false;
        throw new Error("transient project reread failure");
      }
      return projectId ? effective() : global;
    });
    const updateLimitsSettings = vi.fn(async (body: { session_spend_ceiling_nano_usd: number }, projectId?: string) => {
      const usd = body.session_spend_ceiling_nano_usd / NANO_PER_USD;
      writes.push({ scope: projectId ? "project" : "global", projectId, usd });
      if (!projectId) {
        global = { ...global, ...body };
        if (failFirstPostWriteProjectRead) {
          failFirstPostWriteProjectRead = false;
          failNextProjectRead = true;
        }
      } else {
        projectOverlay = usd < (global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD ? usd : null;
      }
      return projectId ? effective() : global;
    });

    let committed: CommittedGlobalSpendCeiling | undefined;
    await expect(
      raiseEffectiveSpendCeiling({ getLimitsSettings, updateLimitsSettings } as never, "project-1", 5, {
        onGlobalCommitted: (phase) => { committed = phase; },
      }),
    ).rejects.toThrow("transient project reread failure");

    expect(committed).toBeDefined();
    expect(committed?.projectId).toBe("project-1");
    expect(committed?.targetNanoUsd).toBe(10 * NANO_PER_USD);
    expect(writes).toEqual([{ scope: "global", projectId: undefined, usd: 10 }]);

    // Retry for the same project reconciles the exhausted project overlay without a second global raise.
    const reconciled = await raiseEffectiveSpendCeiling(
      { getLimitsSettings, updateLimitsSettings } as never,
      "project-1",
      5,
      { committedGlobal: committed },
    );
    expect(reconciled.scope).toBe("global");
    expect((global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD).toBe(10);
    expect(writes).toEqual([
      { scope: "global", projectId: undefined, usd: 10 },
      { scope: "project", projectId: "project-1", usd: 10 },
    ]);

    // A different project scope must NOT reuse project-1's committed phase.
    failNextProjectRead = false;
    await raiseEffectiveSpendCeiling(
      { getLimitsSettings, updateLimitsSettings } as never,
      "project-2",
      10,
      { committedGlobal: committed },
    );
    expect((global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD).toBe(20);
  });

  it.each([
    { name: "global ceiling lowered below committed target", mutate: (g: SettingsLimitsResponse) => ({ ...g, session_spend_ceiling_nano_usd: 7 * NANO_PER_USD }), spent: 5 },
    { name: "global ceiling disabled externally", mutate: (g: SettingsLimitsResponse) => ({ ...g, spend_ceiling_enabled: false }), spent: 5 },
    { name: "spend reached committed target before reconciliation", mutate: (g: SettingsLimitsResponse) => g, spent: 10 },
  ])("fails closed without writing or silently compounding when $name", async (scenario) => {
    const committedLimits = limits(10);
    const liveGlobal = scenario.mutate(committedLimits);
    const projectOverlay = { ...limits(5), scope: "project" as const };
    const getLimitsSettings = vi.fn(async (projectId?: string) => (projectId ? projectOverlay : liveGlobal));
    const updateLimitsSettings = vi.fn();
    const committed: CommittedGlobalSpendCeiling = {
      projectId: "project-1",
      limits: committedLimits,
      targetNanoUsd: 10 * NANO_PER_USD,
    };

    await expect(
      raiseEffectiveSpendCeiling(
        { getLimitsSettings, updateLimitsSettings } as never,
        "project-1",
        scenario.spent,
        { committedGlobal: committed },
      ),
    ).rejects.toBeInstanceOf(SpendCeilingReconcileError);

    expect(updateLimitsSettings).not.toHaveBeenCalled();
  });
});
