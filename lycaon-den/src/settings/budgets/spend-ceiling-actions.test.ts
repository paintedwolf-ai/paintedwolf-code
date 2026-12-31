import { describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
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

  it("raises an explicit matching project overlay during a proactive raise while leaving other projects untouched", async () => {
    let global = limits(5);
    const projects: Record<string, SettingsLimitsResponse> = {
      "project-1": { ...limits(5), scope: "project" },
      "project-2": { ...limits(5), scope: "project" },
    };
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const getLimitsSettings = vi.fn(async (projectId?: string) => {
      if (!projectId) return { ...global };
      const proj = projects[projectId];
      if (!proj) return { ...global, scope: "project" as const };
      const effUsd = Math.min(
        (global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD,
        (proj.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD,
      );
      return { ...proj, session_spend_ceiling_nano_usd: effUsd * NANO_PER_USD };
    });
    const updateLimitsSettings = vi.fn(async (
      body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
      projectId?: string,
    ) => {
      const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
      writes.push({ scope: projectId ? "project" : "global", projectId, usd });
      if (!projectId) {
        global = { ...global, ...body };
        return { ...global };
      }
      const prev = projects[projectId] ?? { ...global, scope: "project" as const };
      projects[projectId] = { ...prev, ...body, scope: "project" };
      return { ...projects[projectId] };
    });

    const result = await raiseEffectiveSpendCeiling(
      { getLimitsSettings, updateLimitsSettings } as never,
      "project-1",
      4.25,
    );

    expect(result.scope).toBe("global");
    expect(writes).toEqual([
      { scope: "global", projectId: undefined, usd: 10 },
      { scope: "project", projectId: "project-1", usd: 10 },
    ]);
    expect((await getLimitsSettings("project-1")).session_spend_ceiling_nano_usd).toBe(10 * NANO_PER_USD);
    expect((await getLimitsSettings("project-2")).session_spend_ceiling_nano_usd).toBe(5 * NANO_PER_USD);
  });

  it("caps project reconciliation at the intended target even if global was externally raised higher", async () => {
    const global = limits(50);
    const projects: Record<string, SettingsLimitsResponse> = {
      "project-1": { ...limits(5), scope: "project" },
      "project-2": { ...limits(5), scope: "project" },
    };
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const getLimitsSettings = vi.fn(async (projectId?: string) =>
      projectId ? { ...(projects[projectId] ?? { ...global, scope: "project" as const }) } : { ...global },
    );
    const updateLimitsSettings = vi.fn(async (
      body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
      projectId?: string,
    ) => {
      const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
      writes.push({ scope: projectId ? "project" : "global", projectId, usd });
      if (projectId) {
        const prev = projects[projectId] ?? { ...global, scope: "project" as const };
        projects[projectId] = { ...prev, ...body, scope: "project" };
        return { ...projects[projectId] };
      }
      return { ...global };
    });

    const committed: CommittedGlobalSpendCeiling = {
      projectId: "project-1",
      previousGlobalNanoUsd: 5 * NANO_PER_USD,
      previousProjectNanoUsd: 5 * NANO_PER_USD,
      previousProjectEnabled: true,
      targetNanoUsd: 10 * NANO_PER_USD,
    };

    await raiseEffectiveSpendCeiling(
      { getLimitsSettings, updateLimitsSettings } as never,
      "project-1",
      9.75,
      { committedGlobal: committed },
    );

    expect(writes).toEqual([{ scope: "project", projectId: "project-1", usd: 10 }]);
    expect(projects["project-1"]?.session_spend_ceiling_nano_usd).toBe(10 * NANO_PER_USD);
    expect(projects["project-2"]?.session_spend_ceiling_nano_usd).toBe(5 * NANO_PER_USD);
  });

  it("preserves an explicitly tightened project limit changed during the global raise", async () => {
    let global = limits(5);
    let projectOverlay: SettingsLimitsResponse = { ...limits(5), scope: "project" };
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const getLimitsSettings = vi.fn(async (projectId?: string) =>
      projectId ? { ...projectOverlay } : { ...global },
    );
    const updateLimitsSettings = vi.fn(async (
      body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
      projectId?: string,
    ) => {
      const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
      writes.push({ scope: projectId ? "project" : "global", projectId, usd });
      if (!projectId) {
        global = { ...global, ...body };
        // Concurrent user explicitly tightens project-1 to $3 during the global write.
        projectOverlay = { ...limits(3), scope: "project" };
        return { ...global };
      }
      projectOverlay = { ...projectOverlay, ...body, scope: "project" };
      return { ...projectOverlay };
    });

    await expect(
      raiseEffectiveSpendCeiling(
        { getLimitsSettings, updateLimitsSettings } as never,
        "project-1",
        5,
      ),
    ).rejects.toBeInstanceOf(SpendCeilingReconcileError);

    expect(writes).toEqual([{ scope: "global", projectId: undefined, usd: 10 }]);
    expect(projectOverlay.session_spend_ceiling_nano_usd).toBe(3 * NANO_PER_USD);
  });

  it("distinguishes lost acknowledgement from definite 4xx refusal and manual rollback", async () => {
    // 1. Lost ack: server commits $10, response drops; onGlobalAttempt fires, onGlobalRejected does not.
    let global = limits(5);
    const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
    let attemptRecord: CommittedGlobalSpendCeiling | undefined;
    let rejectedCount = 0;
    const lostAckClient = {
      getLimitsSettings: vi.fn(async (projectId?: string) =>
        projectId ? { ...global, scope: "project" as const } : { ...global },
      ),
      updateLimitsSettings: vi.fn(async (
        body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
        projectId?: string,
      ) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: projectId ? "project" : "global", usd });
        if (!projectId) {
          global = { ...global, ...body };
          throw new Error("connection dropped after server commit");
        }
        return { ...global, scope: "project" as const };
      }),
    };

    await expect(
      raiseEffectiveSpendCeiling(lostAckClient as never, "project-1", 5, {
        onGlobalAttempt: (pending) => {
          attemptRecord = pending;
        },
        onGlobalRejected: () => {
          rejectedCount++;
        },
      }),
    ).rejects.toThrow("connection dropped");
    expect(attemptRecord?.targetNanoUsd).toBe(10 * NANO_PER_USD);
    expect(rejectedCount).toBe(0);

    // Retry reconciles without a second global write.
    const reconciled = await raiseEffectiveSpendCeiling(lostAckClient as never, "project-1", 5, {
      committedGlobal: attemptRecord,
    });
    expect(reconciled.limits.session_spend_ceiling_nano_usd).toBe(10 * NANO_PER_USD);
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);

    // 2. Manual rollback to prior $5 after ambiguous error: fails closed without rewriting.
    global = limits(5);
    await expect(
      raiseEffectiveSpendCeiling(lostAckClient as never, "project-1", 5, {
        committedGlobal: attemptRecord,
      }),
    ).rejects.toBeInstanceOf(SpendCeilingReconcileError);
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);

    // 3. Definite 422 refusal before commit: onGlobalRejected clears pending attempt for retry.
    let refusalGlobal = limits(5);
    let refusedOnce = false;
    let definiteRejects = 0;
    const refusalClient = {
      getLimitsSettings: vi.fn(async (projectId?: string) =>
        projectId ? { ...refusalGlobal, scope: "project" as const } : { ...refusalGlobal },
      ),
      updateLimitsSettings: vi.fn(async (
        body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
        projectId?: string,
      ) => {
        if (!projectId && !refusedOnce) {
          refusedOnce = true;
          throw new LycaonApiError("validation rejected", 422, "invalid_request");
        }
        if (!projectId) refusalGlobal = { ...refusalGlobal, ...body };
        return projectId ? { ...refusalGlobal, scope: "project" as const } : { ...refusalGlobal };
      }),
    };

    await expect(
      raiseEffectiveSpendCeiling(refusalClient as never, "project-1", 5, {
        onGlobalRejected: () => {
          definiteRejects++;
        },
      }),
    ).rejects.toBeInstanceOf(LycaonApiError);
    expect(definiteRejects).toBe(1);
    expect(refusalGlobal.session_spend_ceiling_nano_usd).toBe(5 * NANO_PER_USD);
  });

  it("tracks pending intent for project-only writes across lost ack, tighter limit, and 422 refusal", async () => {
    const global = limits(20);
    let projectOverlay: SettingsLimitsResponse = { ...limits(5), scope: "project" };
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    let pending: CommittedGlobalSpendCeiling | undefined;
    let rejects = 0;

    const client = {
      getLimitsSettings: vi.fn(async (pid?: string) => (pid ? { ...projectOverlay } : { ...global })),
      updateLimitsSettings: vi.fn(async (
        body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
        pid?: string,
      ) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: pid ? "project" : "global", projectId: pid, usd });
        if (pid) {
          projectOverlay = { ...projectOverlay, ...body, scope: "project" };
          throw new Error("socket closed after project commit");
        }
        return { ...global };
      }),
    };

    await expect(
      raiseEffectiveSpendCeiling(client as never, "project-1", 5, {
        onGlobalAttempt: (p) => {
          pending = p;
        },
        onGlobalRejected: () => {
          rejects++;
        },
      }),
    ).rejects.toThrow("socket closed");
    expect(pending?.scope).toBe("project");
    expect(pending?.targetNanoUsd).toBe(10 * NANO_PER_USD);
    expect(rejects).toBe(0);

    // Retry reconciles at $10 without compounding to $20 or touching global.
    const reconciled = await raiseEffectiveSpendCeiling(client as never, "project-1", 5, {
      committedGlobal: pending,
    });
    expect(reconciled.scope).toBe("project");
    expect(reconciled.limits.session_spend_ceiling_nano_usd).toBe(10 * NANO_PER_USD);
    expect(writes).toEqual([{ scope: "project", projectId: "project-1", usd: 10 }]);

    // Tighter user limit ($3) or disabled project fails closed without overwriting.
    projectOverlay = { ...limits(3), scope: "project" };
    await expect(
      raiseEffectiveSpendCeiling(client as never, "project-1", 5, { committedGlobal: pending }),
    ).rejects.toBeInstanceOf(SpendCeilingReconcileError);
    expect(projectOverlay.session_spend_ceiling_nano_usd).toBe(3 * NANO_PER_USD);
    expect(writes).toEqual([{ scope: "project", projectId: "project-1", usd: 10 }]);

    // Definite 422 refusal on project write clears pending intent via onGlobalRejected.
    let refusedOnce = false;
    let projectRejects = 0;
    const refusalClient = {
      getLimitsSettings: vi.fn(async (pid?: string) => (pid ? { ...limits(5), scope: "project" as const } : { ...global })),
      updateLimitsSettings: vi.fn(async () => {
        if (!refusedOnce) {
          refusedOnce = true;
          throw new LycaonApiError("validation rejected", 422, "invalid_request");
        }
        return { ...limits(10), scope: "project" as const };
      }),
    };
    await expect(
      raiseEffectiveSpendCeiling(refusalClient as never, "project-1", 5, {
        onGlobalRejected: () => {
          projectRejects++;
        },
      }),
    ).rejects.toBeInstanceOf(LycaonApiError);
    expect(projectRejects).toBe(1);
  });
});
