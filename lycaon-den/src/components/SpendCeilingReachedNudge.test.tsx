import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { LycaonApiError } from "../api/http.ts";
import type { CostSummary, SettingsLimitsResponse } from "../api/types.ts";
import { API_ERROR_CODE } from "../api/vocab.generated.ts";
import { createNoticeStore } from "../notices/notice-store.ts";
import { sessionScope } from "../notices/notice-scope.ts";
import { NANO_PER_USD } from "../cost/nano-usd.ts";
import { SpendCeilingReachedNudge, spendCeilingReachedNotice } from "./SpendCeilingReachedNudge.tsx";

const limitsDoc = (): SettingsLimitsResponse => ({
  scope: "global",
  max_iterations: 500,
  overlay_promote_max_iterations: 150,
  max_tool_result_bytes: 131072,
  coordinator_loop: true,
  max_coordinator_loop_cycles: 64,
  llm_turn_timeout_ms: 10800000,
  coordinator_host_turn_timeout_ms: 10800000,
  coordinator_max_sleep_ms: 10800000,
  await_parent_workers_timeout_ms: 10800000,
  session_spend_ceiling_nano_usd: 5 * NANO_PER_USD,
  spend_ceiling_enabled: true,
  spend_soft_stop: true,
  merged_from: ["bundled"],
});

describe("SpendCeilingReachedNudge", () => {
  it.each(["before", "during", "removed"])("raises without submitting when unsent content exists %s the request", async (timing) => {
    const notices = createNoticeStore();
    notices.publish({ code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." }, sessionScope("proj-1", "sess-1"));
    const [hasUnsentContent, setHasUnsentContent] = createSignal(timing !== "during");
    let resolveSummary!: (summary: Pick<CostSummary, "estimated_nano_usd">) => void;
    const getCostSummary = vi.fn(() => new Promise<Pick<CostSummary, "estimated_nano_usd">>((resolve) => { resolveSummary = resolve; }));
    let limits = limitsDoc();
    const updateLimitsSettings = vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">) => {
      limits = { ...limits, ...body };
      return limits;
    });
    const onResume = vi.fn();
    render(() => <SpendCeilingReachedNudge
      client={{ getCostSummary, getLimitsSettings: vi.fn(async () => limits), updateLimitsSettings } as never}
      notices={notices} sessionId="sess-1" projectId="proj-1"
      hasUnsentContent={hasUnsentContent()} onResume={onResume} onOpenBudgets={vi.fn()}
    />);
    const button = screen.getByTestId("system-nudge-primary");
    expect(button.textContent).toBe(timing === "during" ? "Raise ceiling & resume" : "Raise ceiling");
    fireEvent.click(button);
    setHasUnsentContent(timing !== "removed");
    resolveSummary({ estimated_nano_usd: 5 * NANO_PER_USD });
    await waitFor(() => expect(screen.queryByTestId("spend-ceiling-reached-nudge")).toBeNull());
    expect(updateLimitsSettings).toHaveBeenCalledOnce();
    expect(limits.session_spend_ceiling_nano_usd).toBeGreaterThan(5 * NANO_PER_USD);
    expect(onResume).not.toHaveBeenCalled();
  });
  it.each(["summary", "limits", "update", "resume", "refused"] as const)("retains a retry after %s fails without repeating a completed raise", async (stage) => {
    const notices = createNoticeStore();
    notices.publish({
      code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused.",
    }, sessionScope("proj-1", "sess-1"));
    const getCostSummary = vi.fn().mockResolvedValue({ estimated_nano_usd: 5 * NANO_PER_USD } satisfies Pick<CostSummary, "estimated_nano_usd">);
    let global = limitsDoc();
    const getLimitsSettings = vi.fn(async (pid?: string) =>
      pid ? { ...global, scope: "project" as const } : { ...global },
    );
    const updateLimitsSettings = vi.fn(async (
      body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
      pid?: string,
    ) => {
      if (!pid) global = { ...global, ...body };
      return pid ? { ...global, scope: "project" as const } : { ...global };
    });
    const onResume = vi.fn().mockResolvedValue(undefined);
    const operations = { summary: getCostSummary, limits: getLimitsSettings, update: updateLimitsSettings, resume: onResume };
    if (stage === "refused") onResume.mockResolvedValueOnce(false);
    else if (stage === "update") {
      updateLimitsSettings.mockRejectedValueOnce(
        new LycaonApiError("Validation rejected", 422, API_ERROR_CODE.INVALID_REQUEST),
      );
    } else operations[stage].mockRejectedValueOnce(new Error("Connection interrupted"));
    render(() => <SpendCeilingReachedNudge
      client={{ getCostSummary, getLimitsSettings, updateLimitsSettings } as never}
      notices={notices} sessionId="sess-1" projectId="proj-1"
      onResume={onResume} onOpenBudgets={vi.fn()}
    />);

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(screen.queryByTestId("spend-ceiling-reached-nudge")).not.toBeNull();
    expect((screen.getByTestId("system-nudge-primary") as HTMLButtonElement).disabled).toBe(false);
    const raised = stage === "resume" || stage === "refused";
    if (!raised) expect(onResume).not.toHaveBeenCalled();
    const writesBeforeRetry = updateLimitsSettings.mock.calls.length;
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(screen.queryByTestId("spend-ceiling-reached-nudge")).toBeNull());
    expect(onResume).toHaveBeenCalledTimes(raised ? 2 : 1);
    if (raised) expect(updateLimitsSettings).toHaveBeenCalledTimes(writesBeforeRetry);
  });

  it("stays hidden without a spend-ceiling notice", () => {
    const notices = createNoticeStore();
    render(() => (
      <SpendCeilingReachedNudge
        client={{} as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={vi.fn()}
        onOpenBudgets={vi.fn()}
      />
    ));
    expect(screen.queryByTestId("spend-ceiling-reached-nudge")).toBeNull();
  });

  it("renders the notice and opens Budgets from the secondary action", async () => {
    const notices = createNoticeStore();
    notices.publish(
      {
        code: "session_spend_ceiling_reached",
        title: "Spend ceiling reached",
        message: "This session stopped at its spend ceiling ($5.00).",
      },
      sessionScope("proj-1", "sess-1"),
    );
    const onOpenBudgets = vi.fn();
    render(() => (
      <SpendCeilingReachedNudge
        client={{} as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={vi.fn()}
        onOpenBudgets={onOpenBudgets}
      />
    ));

    const nudge = await screen.findByTestId("spend-ceiling-reached-nudge");
    expect(nudge.textContent).toContain("Spend ceiling reached");
    fireEvent.click(screen.getByTestId("system-nudge-secondary"));
    expect(onOpenBudgets).toHaveBeenCalledOnce();
  });

  it.each([0, 4.5])("refreshes a cached estimate of %s and publishes the raised ceiling before resuming", async (cachedSpend) => {
    const getCostSummary = vi.fn().mockResolvedValue({ estimated_nano_usd: 12_000_000_000 });
    const getLimitsSettings = vi.fn()
      .mockResolvedValueOnce(limitsDoc())
      .mockResolvedValueOnce(limitsDoc())
      .mockResolvedValue({ ...limitsDoc(), session_spend_ceiling_nano_usd: 13 * NANO_PER_USD });
    const updateLimitsSettings = vi.fn().mockResolvedValue({
      ...limitsDoc(),
      session_spend_ceiling_nano_usd: 13 * NANO_PER_USD,
    });
    const onLimitsUpdated = vi.fn();
    const onResume = vi.fn(async () => {
      expect(onLimitsUpdated).toHaveBeenCalledWith({
        scope: "global",
        limits: expect.objectContaining({ session_spend_ceiling_nano_usd: 13 * NANO_PER_USD }),
      });
    });
    const notices = createNoticeStore();
    notices.publish(
      {
        code: "session_spend_ceiling_reached",
        title: "Spend ceiling reached",
        message: "This session stopped at its spend ceiling ($5.00).",
      },
      sessionScope("proj-1", "sess-1"),
    );

    render(() => (
      <SpendCeilingReachedNudge
        client={{ getCostSummary, getLimitsSettings, updateLimitsSettings } as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        spentUsd={cachedSpend}
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));

    await screen.findByTestId("spend-ceiling-reached-nudge");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));

    await waitFor(() => {
      expect(getLimitsSettings).toHaveBeenCalledWith();
      expect(getLimitsSettings).toHaveBeenCalledWith("proj-1");
      expect(updateLimitsSettings).toHaveBeenCalled();
      expect(onResume).toHaveBeenCalledOnce();
      expect(getCostSummary).toHaveBeenCalledWith("sess-1");
    });

    expect(updateLimitsSettings.mock.calls.length).toBeGreaterThan(0);
    const firstCall = updateLimitsSettings.mock.calls[0];
    if (!firstCall) {
      throw new Error("expected updateLimitsSettings to be called");
    }
    const [body, projectId] = firstCall;
    expect((body as SettingsLimitsResponse).spend_ceiling_enabled).toBe(true);
    expect((body as SettingsLimitsResponse).session_spend_ceiling_nano_usd).toBe(13 * NANO_PER_USD);
    expect(projectId).toBeUndefined();
    await waitFor(() =>
      expect(screen.queryByTestId("spend-ceiling-reached-nudge")).toBeNull(),
    );
  });

  it("reconciles retry after a committed global write and failed project reread without compounding", async () => {
    let global = limitsDoc();
    let failNextProjectReread = false;
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const getCostSummary = vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD }));
    const getLimitsSettings = vi.fn(async (projectId?: string) => {
      if (projectId && failNextProjectReread) {
        failNextProjectReread = false;
        throw new Error("transient project reread 503");
      }
      return projectId ? { ...global, scope: "project" as const } : global;
    });
    const updateLimitsSettings = vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, projectId?: string) => {
      const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
      writes.push({ scope: projectId ? "project" : "global", projectId, usd });
      if (!projectId) {
        global = { ...global, ...body };
        failNextProjectReread = true;
      }
      return projectId ? { ...global, scope: "project" as const } : global;
    });
    const onResume = vi.fn().mockResolvedValue(undefined);
    const onLimitsUpdated = vi.fn();
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );

    render(() => (
      <SpendCeilingReachedNudge
        client={{ getCostSummary, getLimitsSettings, updateLimitsSettings } as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));

    // 1st click commits global $10, then post-write project GET fails transiently.
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(writes).toEqual([{ scope: "global", projectId: undefined, usd: 10 }]);
    expect(onResume).not.toHaveBeenCalled();

    // 2nd click reconciles without issuing a second global write to $20.
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(screen.queryByTestId("spend-ceiling-reached-nudge")).toBeNull());
    expect(writes).toEqual([{ scope: "global", projectId: undefined, usd: 10 }]);
    expect((global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD).toBe(10);
    expect(onLimitsUpdated).toHaveBeenCalledOnce();
    expect(onResume).toHaveBeenCalledOnce();
  });

  it("reconciles an explicit project overlay on retry after a failed post-write reread without double global raise", async () => {
    let global = limitsDoc();
    let projectOverlay: number | null = 5;
    let failNextProjectReread = false;
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const effective = () => ({
      ...global,
      scope: "project" as const,
      session_spend_ceiling_nano_usd: Math.min(
        global.session_spend_ceiling_nano_usd ?? 0,
        projectOverlay != null ? projectOverlay * NANO_PER_USD : Infinity,
      ),
    });
    const getCostSummary = vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD }));
    const getLimitsSettings = vi.fn(async (projectId?: string) => {
      if (projectId && failNextProjectReread) {
        failNextProjectReread = false;
        throw new Error("transient project reread 503");
      }
      return projectId ? effective() : global;
    });
    const updateLimitsSettings = vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, projectId?: string) => {
      const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
      writes.push({ scope: projectId ? "project" : "global", projectId, usd });
      if (!projectId) {
        global = { ...global, ...body };
        failNextProjectReread = true;
      } else {
        projectOverlay = usd < (global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD ? usd : null;
      }
      return projectId ? effective() : global;
    });
    const onResume = vi.fn().mockResolvedValue(undefined);
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );

    render(() => (
      <SpendCeilingReachedNudge
        client={{ getCostSummary, getLimitsSettings, updateLimitsSettings } as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(writes).toEqual([{ scope: "global", projectId: undefined, usd: 10 }]);

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(screen.queryByTestId("spend-ceiling-reached-nudge")).toBeNull());
    expect(writes).toEqual([
      { scope: "global", projectId: undefined, usd: 10 },
      { scope: "project", projectId: "proj-1", usd: 10 },
    ]);
    expect((global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD).toBe(10);
    expect(onResume).toHaveBeenCalledOnce();
  });

  it("does not reuse a committed phase across a session or project scope change", async () => {
    let global = limitsDoc();
    let failProjectReread = true;
    const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
    const [sessionId, setSessionId] = createSignal("sess-1");
    const [projectId, setProjectId] = createSignal("proj-1");
    const getCostSummary = vi.fn(async (sid: string) => ({
      estimated_nano_usd: (sid === "sess-1" ? 5 : 10) * NANO_PER_USD,
    }));
    const getLimitsSettings = vi.fn(async (pid?: string) => {
      if (pid && failProjectReread && (global.session_spend_ceiling_nano_usd ?? 0) === 10 * NANO_PER_USD) {
        failProjectReread = false;
        throw new Error("transient project reread 503");
      }
      return pid ? { ...global, scope: "project" as const } : global;
    });
    const updateLimitsSettings = vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
      const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
      writes.push({ scope: pid ? "project" : "global", usd });
      if (!pid) global = { ...global, ...body };
      return pid ? { ...global, scope: "project" as const } : global;
    });
    const onResume = vi.fn().mockResolvedValue(undefined);
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-2", "sess-2"),
    );

    render(() => (
      <SpendCeilingReachedNudge
        client={{ getCostSummary, getLimitsSettings, updateLimitsSettings } as never}
        notices={notices}
        sessionId={sessionId()}
        projectId={projectId()}
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    // Commit global $10 on sess-1/proj-1, then fail project reread.
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);

    // Switch scope to sess-2/proj-2: must perform a fresh raise for the new scope ($10 -> $20).
    setSessionId("sess-2");
    setProjectId("proj-2");
    await screen.findByTestId("spend-ceiling-reached-nudge");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledOnce());
    expect(writes).toEqual([
      { scope: "global", usd: 10 },
      { scope: "global", usd: 20 },
    ]);
  });

  it("aborts without wrong-session continuation or wrong-project update when session/project switches during pending summary or write", async () => {
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-2", "sess-2"),
    );

    // Case 1: switch during pending getCostSummary -> zero writes, zero callbacks.
    const [sessionId, setSessionId] = createSignal("sess-1");
    const [projectId, setProjectId] = createSignal("proj-1");
    let resolveSummary!: (summary: Pick<CostSummary, "estimated_nano_usd">) => void;
    const getCostSummary = vi.fn(() => new Promise<Pick<CostSummary, "estimated_nano_usd">>((resolve) => {
      resolveSummary = resolve;
    }));
    let resolveWrite!: (value: SettingsLimitsResponse) => void;
    const global = limitsDoc();
    const getLimitsSettings = vi.fn(async (pid?: string) => (pid ? { ...global, scope: "project" as const } : global));
    const updateLimitsSettings = vi.fn(() => new Promise<SettingsLimitsResponse>((resolve) => {
      resolveWrite = resolve;
    }));
    const onResume = vi.fn();
    const onLimitsUpdated = vi.fn();

    render(() => (
      <SpendCeilingReachedNudge
        client={{ getCostSummary, getLimitsSettings, updateLimitsSettings } as never}
        notices={notices}
        sessionId={sessionId()}
        projectId={projectId()}
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    setSessionId("sess-2");
    setProjectId("proj-2");
    resolveSummary({ estimated_nano_usd: 5 * NANO_PER_USD });
    await Promise.resolve();
    await Promise.resolve();
    expect(updateLimitsSettings).not.toHaveBeenCalled();
    expect(onLimitsUpdated).not.toHaveBeenCalled();
    expect(onResume).not.toHaveBeenCalled();

    // Case 2: switch back to sess-1/proj-1 during pending updateLimitsSettings with a stateful client
    // so reconciliation actually completes with exact write count and destination, without stale callbacks.
    let globalState = limitsDoc();
    const case2Writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const statefulGetLimits = vi.fn(async (pid?: string) =>
      pid ? { ...globalState, scope: "project" as const } : { ...globalState },
    );
    const statefulUpdateLimits = vi.fn((body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
      const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
      case2Writes.push({ scope: pid ? "project" : "global", projectId: pid, usd });
      if (!pid) {
        return new Promise<SettingsLimitsResponse>((resolve) => {
          resolveWrite = (next) => {
            globalState = { ...globalState, ...next };
            resolve({ ...globalState });
          };
        });
      }
      return Promise.resolve({ ...globalState, scope: "project" as const });
    });

    cleanup();
    const [sessionId2, setSessionId2] = createSignal("sess-2");
    const [projectId2, setProjectId2] = createSignal("proj-2");
    const onResume2 = vi.fn();
    const onLimitsUpdated2 = vi.fn();
    render(() => (
      <SpendCeilingReachedNudge
        client={{
          getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
          getLimitsSettings: statefulGetLimits,
          updateLimitsSettings: statefulUpdateLimits,
        } as never}
        notices={notices}
        sessionId={sessionId2()}
        projectId={projectId2()}
        onResume={onResume2}
        onLimitsUpdated={onLimitsUpdated2}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(case2Writes).toHaveLength(1));
    setSessionId2("sess-1");
    setProjectId2("proj-1");
    resolveWrite({ ...globalState, session_spend_ceiling_nano_usd: 10 * NANO_PER_USD });
    await waitFor(() => expect(statefulGetLimits).toHaveBeenCalledTimes(3));
    await Promise.resolve();
    await Promise.resolve();
    expect(case2Writes).toEqual([{ scope: "global", projectId: undefined, usd: 10 }]);
    expect(onLimitsUpdated2).not.toHaveBeenCalled();
    expect(onResume2).not.toHaveBeenCalled();
  });

  it("guards against disposal during pending summary without reading or writing limits, contrasted with a valid mounted control", async () => {
    const makeStatefulClient = () => {
      let global = limitsDoc();
      const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
      const getLimitsSettings = vi.fn(async (pid?: string) =>
        pid ? { ...global, scope: "project" as const } : { ...global },
      );
      const updateLimitsSettings = vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: pid ? "project" : "global", usd });
        if (!pid) global = { ...global, ...body };
        return pid ? { ...global, scope: "project" as const } : { ...global };
      });
      return { getLimitsSettings, updateLimitsSettings, writes };
    };

    // Valid mounted control proves the stateful client completes end-to-end.
    const mountedNotices = createNoticeStore();
    mountedNotices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    const mountedClient = makeStatefulClient();
    const mountedResume = vi.fn();
    const mountedUpdated = vi.fn();
    const mountedView = render(() => (
      <SpendCeilingReachedNudge
        client={{
          getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
          ...mountedClient,
        } as never}
        notices={mountedNotices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={mountedResume}
        onLimitsUpdated={mountedUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(mountedResume).toHaveBeenCalledOnce());
    expect(mountedClient.getLimitsSettings).toHaveBeenCalled();
    expect(mountedClient.writes).toEqual([{ scope: "global", usd: 10 }]);
    expect(mountedUpdated).toHaveBeenCalledOnce();
    mountedView.unmount();

    // Unmounted during pending summary with the exact same stateful client: zero settings reads or writes.
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    let resolveSummary!: (summary: Pick<CostSummary, "estimated_nano_usd">) => void;
    const getCostSummary = vi.fn(() => new Promise<Pick<CostSummary, "estimated_nano_usd">>((resolve) => {
      resolveSummary = resolve;
    }));
    const disposedClient = makeStatefulClient();
    const onResume = vi.fn();
    const onLimitsUpdated = vi.fn();

    const view = render(() => (
      <SpendCeilingReachedNudge
        client={{ getCostSummary, ...disposedClient } as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    view.unmount();
    resolveSummary({ estimated_nano_usd: 5 * NANO_PER_USD });
    await Promise.resolve();
    await Promise.resolve();
    expect(disposedClient.getLimitsSettings).not.toHaveBeenCalled();
    expect(disposedClient.updateLimitsSettings).not.toHaveBeenCalled();
    expect(onLimitsUpdated).not.toHaveBeenCalled();
    expect(onResume).not.toHaveBeenCalled();
  });

  it("preserves recovery across actual unmount and remount for failed reread, failed resume, and in-flight writes without compounding", async () => {
    // 1. Committed global $5 -> $10 + failed project reread, then actual unmount & remount: reconciles at $10.
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    let global = limitsDoc();
    let failRereadOnce = true;
    const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
    const client = {
      getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
      getLimitsSettings: vi.fn(async (pid?: string) => {
        if (pid && failRereadOnce && (global.session_spend_ceiling_nano_usd ?? 0) === 10 * NANO_PER_USD) {
          failRereadOnce = false;
          throw new Error("transient project reread 503");
        }
        return pid ? { ...global, scope: "project" as const } : { ...global };
      }),
      updateLimitsSettings: vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: pid ? "project" : "global", usd });
        if (!pid) global = { ...global, ...body };
        return pid ? { ...global, scope: "project" as const } : { ...global };
      }),
    };
    const onResume = vi.fn().mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    const onLimitsUpdated = vi.fn();

    const mount1 = render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);

    // Unmount and remount after failed project reread: retry reconciles without compounding.
    mount1.unmount();
    const mount2 = render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);
    expect(onLimitsUpdated).toHaveBeenCalledOnce();
    expect(screen.getByTestId("system-nudge-primary").textContent).toBe("Resume");

    // Unmount and remount after failed resume: button stays "Resume" and completes without a 2nd global write.
    mount2.unmount();
    render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));
    expect(screen.getByTestId("system-nudge-primary").textContent).toBe("Resume");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledTimes(2));
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);
    expect((global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD).toBe(10);

    // Independent new pause notice after prior notice retired performs a fresh raise ($10 -> $20).
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Paused again." },
      sessionScope("proj-1", "sess-1"),
    );
    await screen.findByTestId("spend-ceiling-reached-nudge");
    expect(screen.getByTestId("system-nudge-primary").textContent).toBe("Raise ceiling & resume");
    onResume.mockResolvedValueOnce(true);
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledTimes(3));
    expect(writes).toEqual([
      { scope: "global", usd: 10 },
      { scope: "global", usd: 20 },
    ]);
  });

  it("blocks same-notice simultaneous retry across in-flight remount before acknowledgement", async () => {
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    let global = limitsDoc();
    let resolveGlobalWrite!: (value: SettingsLimitsResponse) => void;
    const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
    const client = {
      getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
      getLimitsSettings: vi.fn(async (pid?: string) =>
        pid ? { ...global, scope: "project" as const } : { ...global },
      ),
      updateLimitsSettings: vi.fn((body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: pid ? "project" : "global", usd });
        return new Promise<SettingsLimitsResponse>((resolve) => {
          resolveGlobalWrite = (next) => {
            global = { ...global, ...next };
            resolve({ ...global });
          };
        });
      }),
    };
    const onResume = vi.fn().mockResolvedValue(true);

    const mount1 = render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(writes).toHaveLength(1));

    // Unmount before acknowledgement and remount while the write is still in flight.
    mount1.unmount();
    render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    const primary = screen.getByTestId("system-nudge-primary") as HTMLButtonElement;
    expect(primary.disabled).toBe(true);
    fireEvent.click(primary);
    expect(writes).toHaveLength(1);

    // Once the in-flight write settles, mount2 transitions cleanly to "Resume" without a second write.
    resolveGlobalWrite({ ...global, session_spend_ceiling_nano_usd: 10 * NANO_PER_USD });
    await waitFor(() => {
      const btn = screen.getByTestId("system-nudge-primary") as HTMLButtonElement;
      expect(btn.disabled).toBe(false);
      expect(btn.textContent).toBe("Resume");
    });
    expect(onResume).not.toHaveBeenCalled();

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledOnce());
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);
  });

  it("isolates recovery across session-only and notice-only changes on the same project and clears retired notices", async () => {
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-2"),
    );

    let global = limitsDoc();
    let failRereadOnce = true;
    const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
    const client = {
      getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
      getLimitsSettings: vi.fn(async (pid?: string) => {
        if (pid && failRereadOnce && (global.session_spend_ceiling_nano_usd ?? 0) === 10 * NANO_PER_USD) {
          failRereadOnce = false;
          throw new Error("transient project reread 503");
        }
        return pid ? { ...global, scope: "project" as const } : { ...global };
      }),
      updateLimitsSettings: vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: pid ? "project" : "global", usd });
        if (!pid) global = { ...global, ...body };
        return pid ? { ...global, scope: "project" as const } : { ...global };
      }),
    };
    const [sessionId, setSessionId] = createSignal("sess-1");
    const onResume = vi.fn().mockResolvedValue(true);

    render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId={sessionId()}
        projectId="proj-1"
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    // Commit $10 on sess-1/proj-1, fail reread.
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);

    // Change ONLY sessionId (same proj-1): fresh raise ($10 -> $20).
    setSessionId("sess-2");
    await screen.findByTestId("spend-ceiling-reached-nudge");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledOnce());
    expect(writes).toEqual([
      { scope: "global", usd: 10 },
      { scope: "global", usd: 20 },
    ]);

    // Change ONLY notice on same sess-2/proj-1: fresh raise ($20 -> $40).
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Paused again." },
      sessionScope("proj-1", "sess-2"),
    );
    await screen.findByTestId("spend-ceiling-reached-nudge");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledTimes(2));
    expect(writes).toEqual([
      { scope: "global", usd: 10 },
      { scope: "global", usd: 20 },
      { scope: "global", usd: 40 },
    ]);

    // Dismiss sess-1's notice (retired) and publish a fresh one: must not reuse stale recovery.
    setSessionId("sess-1");
    await screen.findByTestId("spend-ceiling-reached-nudge");
    fireEvent.click(screen.getByTestId("system-nudge-dismiss"));
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Fresh stop." },
      sessionScope("proj-1", "sess-1"),
    );
    await screen.findByTestId("spend-ceiling-reached-nudge");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledTimes(3));
    expect(writes).toEqual([
      { scope: "global", usd: 10 },
      { scope: "global", usd: 20 },
      { scope: "global", usd: 40 },
      { scope: "global", usd: 80 },
    ]);
  });

  it("reconciles lost acknowledgement without compounding and distinguishes definite 422 refusal", async () => {
    // 1. Lost acknowledgement after global $5 -> $10 commit: retry reconciles at $10 (1 global write).
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    let global = limitsDoc();
    let dropFirstResponse = true;
    const writes: Array<{ scope: "global" | "project"; usd: number }> = [];
    const client = {
      getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
      getLimitsSettings: vi.fn(async (pid?: string) =>
        pid ? { ...global, scope: "project" as const } : { ...global },
      ),
      updateLimitsSettings: vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: pid ? "project" : "global", usd });
        if (!pid) {
          global = { ...global, ...body };
          if (dropFirstResponse) {
            dropFirstResponse = false;
            throw new Error("socket closed after commit");
          }
        }
        return pid ? { ...global, scope: "project" as const } : { ...global };
      }),
    };
    const onResume = vi.fn().mockResolvedValue(true);

    render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledOnce());
    expect(writes).toEqual([{ scope: "global", usd: 10 }]);
    expect((global.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD).toBe(10);

    // 2. Definite 422 refusal before commit: retry cleanly performs the $5 -> $10 raise.
    cleanup();
    const noticesRefusal = createNoticeStore();
    noticesRefusal.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );
    let refusalGlobal = limitsDoc();
    let refuseFirst = true;
    const refusalWrites: Array<{ usd: number; committed: boolean }> = [];
    const refusalClient = {
      getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
      getLimitsSettings: vi.fn(async (pid?: string) =>
        pid ? { ...refusalGlobal, scope: "project" as const } : { ...refusalGlobal },
      ),
      updateLimitsSettings: vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">, pid?: string) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        if (!pid && refuseFirst) {
          refuseFirst = false;
          refusalWrites.push({ usd, committed: false });
          throw new LycaonApiError("rejected before commit", 422, "invalid_request");
        }
        if (!pid) refusalGlobal = { ...refusalGlobal, ...body };
        refusalWrites.push({ usd, committed: true });
        return pid ? { ...refusalGlobal, scope: "project" as const } : { ...refusalGlobal };
      }),
    };
    const onResumeRefusal = vi.fn().mockResolvedValue(true);

    render(() => (
      <SpendCeilingReachedNudge
        client={refusalClient as never}
        notices={noticesRefusal}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResumeRefusal}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResumeRefusal).toHaveBeenCalledOnce());
    expect(refusalWrites).toEqual([
      { usd: 10, committed: false },
      { usd: 10, committed: true },
    ]);
  });

  it.each([
    { label: "global $20 prevents project compounding to $20", globalUsd: 20 },
    { label: "global $10 prevents spillover to global write", globalUsd: 10 },
  ])("reconciles lost project-only acknowledgement across remount ($label)", async ({ globalUsd }) => {
    const notices = createNoticeStore();
    notices.publish(
      { code: "session_spend_ceiling_reached", title: "Spend ceiling reached", message: "Work is paused." },
      sessionScope("proj-1", "sess-1"),
    );

    let global: SettingsLimitsResponse = { ...limitsDoc(), session_spend_ceiling_nano_usd: globalUsd * NANO_PER_USD };
    let projectOverlay: SettingsLimitsResponse = { ...limitsDoc(), scope: "project", session_spend_ceiling_nano_usd: 5 * NANO_PER_USD };
    let dropFirstProjectResponse = true;
    const writes: Array<{ scope: "global" | "project"; projectId?: string; usd: number }> = [];
    const client = {
      getCostSummary: vi.fn(async () => ({ estimated_nano_usd: 5 * NANO_PER_USD })),
      getLimitsSettings: vi.fn(async (pid?: string) => (pid ? { ...projectOverlay } : { ...global })),
      updateLimitsSettings: vi.fn(async (
        body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">,
        pid?: string,
      ) => {
        const usd = (body.session_spend_ceiling_nano_usd ?? 0) / NANO_PER_USD;
        writes.push({ scope: pid ? "project" : "global", projectId: pid, usd });
        if (pid) {
          projectOverlay = { ...projectOverlay, ...body, scope: "project" };
          if (dropFirstProjectResponse) {
            dropFirstProjectResponse = false;
            throw new Error("socket closed after project commit");
          }
          return { ...projectOverlay };
        }
        global = { ...global, ...body };
        return { ...global };
      }),
    };
    const onResume = vi.fn().mockResolvedValue(true);
    const onLimitsUpdated = vi.fn();

    const mount1 = render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await screen.findByRole("alert");
    expect(writes).toEqual([{ scope: "project", projectId: "proj-1", usd: 10 }]);
    expect(onResume).not.toHaveBeenCalled();

    // Actual remount after lost project ack: retry reconciles without a 2nd write or global spillover.
    mount1.unmount();
    render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume}
        onLimitsUpdated={onLimitsUpdated}
        onOpenBudgets={vi.fn()}
      />
    ));

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume).toHaveBeenCalledOnce());
    expect(writes).toEqual([{ scope: "project", projectId: "proj-1", usd: 10 }]);
    expect(global.session_spend_ceiling_nano_usd).toBe(globalUsd * NANO_PER_USD);
    expect(projectOverlay.session_spend_ceiling_nano_usd).toBe(10 * NANO_PER_USD);
    expect(onLimitsUpdated).toHaveBeenCalledWith(expect.objectContaining({ scope: "project" }));
  });

  it("dismisses the exact notice after a delayed resume while unmounted, keeps a newer stop, and preserves the notice on refusal", async () => {
    const setupLimitsClient = () => {
      let limits = limitsDoc();
      return {
        getCostSummary: vi.fn().mockResolvedValue({ estimated_nano_usd: 5 * NANO_PER_USD }),
        getLimitsSettings: vi.fn(async () => limits),
        updateLimitsSettings: vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">) => {
          limits = { ...limits, ...body };
          return limits;
        }),
      };
    };

    // 1. Delayed resume succeeds after unmount -> notice is dismissed.
    const notices1 = createNoticeStore();
    notices1.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $5.00.",
      code: "session_spend_ceiling_reached",
    }, sessionScope("proj-1", "sess-1"));
    let resolveResume1!: (v: boolean) => void;
    const onResume1 = vi.fn(() => new Promise<boolean>((resolve) => { resolveResume1 = resolve; }));
    const m1 = render(() => (
      <SpendCeilingReachedNudge
        client={setupLimitsClient() as never}
        notices={notices1}
        sessionId="sess-1"
        projectId="proj-1"
        onResume={onResume1}
        onOpenBudgets={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume1).toHaveBeenCalledOnce());
    m1.unmount();
    resolveResume1(true);
    await waitFor(() => expect(spendCeilingReachedNotice(notices1, "sess-1")).toBeUndefined());

    // 2. Delayed resume succeeds after a newer stop replaced the same notice -> newer stop is kept.
    const notices2 = createNoticeStore();
    notices2.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $5.00.",
      code: "session_spend_ceiling_reached",
    }, sessionScope("proj-1", "sess-2"));
    let resolveResume2!: (v: boolean) => void;
    const onResume2 = vi.fn(() => new Promise<boolean>((resolve) => { resolveResume2 = resolve; }));
    const m2 = render(() => (
      <SpendCeilingReachedNudge
        client={setupLimitsClient() as never}
        notices={notices2}
        sessionId="sess-2"
        projectId="proj-1"
        onResume={onResume2}
        onOpenBudgets={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume2).toHaveBeenCalledOnce());
    m2.unmount();
    notices2.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $10.00.",
      code: "session_spend_ceiling_reached",
    }, sessionScope("proj-1", "sess-2"));
    resolveResume2(true);
    await new Promise((r) => setTimeout(r, 0));
    expect(spendCeilingReachedNotice(notices2, "sess-2")).toBeDefined();

    // 3. Delayed resume is refused (returns false) while unmounted -> notice stays for retry.
    const notices3 = createNoticeStore();
    notices3.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $5.00.",
      code: "session_spend_ceiling_reached",
    }, sessionScope("proj-1", "sess-3"));
    let resolveResume3!: (v: boolean) => void;
    const onResume3 = vi.fn(() => new Promise<boolean>((resolve) => { resolveResume3 = resolve; }));
    const m3 = render(() => (
      <SpendCeilingReachedNudge
        client={setupLimitsClient() as never}
        notices={notices3}
        sessionId="sess-3"
        projectId="proj-1"
        onResume={onResume3}
        onOpenBudgets={vi.fn()}
      />
    ));
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(onResume3).toHaveBeenCalledOnce());
    m3.unmount();
    resolveResume3(false);
    await new Promise((r) => setTimeout(r, 0));
    expect(spendCeilingReachedNotice(notices3, "sess-3")).toBeDefined();
  });

  it("treats a repeated spend-ceiling notice occurrence as a fresh stop instead of reusing raised recovery", async () => {
    let limits = limitsDoc();
    const updateLimitsSettings = vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">) => {
      limits = { ...limits, ...body };
      return limits;
    });
    const client = {
      getCostSummary: vi.fn().mockResolvedValue({ estimated_nano_usd: 5 * NANO_PER_USD }),
      getLimitsSettings: vi.fn(async () => limits),
      updateLimitsSettings,
    };
    const notices = createNoticeStore();
    const scope = sessionScope("proj-1", "sess-repeat");
    notices.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $5.00.",
      code: "session_spend_ceiling_reached",
    }, scope);

    const onResume = vi.fn()
      .mockResolvedValueOnce(false)
      .mockResolvedValueOnce(true);

    render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-repeat"
        projectId="proj-1"
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    // First occurrence raises the ceiling, then resume fails -> recovery remembers raised=true.
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(screen.getByTestId("system-nudge-primary").textContent).toBe("Resume"));
    expect(updateLimitsSettings).toHaveBeenCalledTimes(1);

    // A repeated spend-ceiling stop arrives on the same notice id (repeats incremented).
    const firstId = spendCeilingReachedNotice(notices, "sess-repeat")?.id;
    notices.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $10.00.",
      code: "session_spend_ceiling_reached",
    }, scope);
    flush();
    expect(spendCeilingReachedNotice(notices, "sess-repeat")?.id).toBe(firstId);
    expect(spendCeilingReachedNotice(notices, "sess-repeat")?.repeats).toBe(2);

    // The new occurrence must ask to raise the ceiling again rather than showing Resume.
    await waitFor(() =>
      expect(screen.getByTestId("system-nudge-primary").textContent).toBe("Raise ceiling & resume"),
    );

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(updateLimitsSettings).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(spendCeilingReachedNotice(notices, "sess-repeat")).toBeUndefined());
  });

  it("blocks a repeated occurrence from starting a concurrent raise while an earlier raise is in flight, then lets it run after release", async () => {
    let limits = limitsDoc();
    let releaseFirstUpdate!: (value: SettingsLimitsResponse) => void;
    let updateCalls = 0;
    const updateLimitsSettings = vi.fn(async (body: Pick<SettingsLimitsResponse, "session_spend_ceiling_nano_usd" | "spend_ceiling_enabled">) => {
      updateCalls += 1;
      const next = { ...limits, ...body };
      if (updateCalls === 1) {
        return await new Promise<SettingsLimitsResponse>((resolve) => {
          releaseFirstUpdate = (val) => {
            limits = val;
            resolve(val);
          };
        });
      }
      limits = next;
      return limits;
    });
    const client = {
      getCostSummary: vi.fn().mockResolvedValue({ estimated_nano_usd: 5 * NANO_PER_USD }),
      getLimitsSettings: vi.fn(async () => limits),
      updateLimitsSettings,
    };
    const notices = createNoticeStore();
    const scope = sessionScope("proj-1", "sess-inflight-repeat");
    notices.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $5.00.",
      code: "session_spend_ceiling_reached",
    }, scope);

    const onResume = vi.fn().mockResolvedValue(true);

    render(() => (
      <SpendCeilingReachedNudge
        client={client as never}
        notices={notices}
        sessionId="sess-inflight-repeat"
        projectId="proj-1"
        onResume={onResume}
        onOpenBudgets={vi.fn()}
      />
    ));

    // Start the first raise and hold updateLimitsSettings in flight.
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(updateLimitsSettings).toHaveBeenCalledTimes(1));
    expect((screen.getByTestId("system-nudge-primary") as HTMLButtonElement).disabled).toBe(true);

    // Notice repeats while the first raise is still running.
    notices.publish({
      severity: "warning",
      title: "Spend ceiling reached",
      message: "Session paused at $5.00 again.",
      code: "session_spend_ceiling_reached",
    }, scope);
    flush();
    expect(spendCeilingReachedNotice(notices, "sess-inflight-repeat")?.repeats).toBe(2);

    // New occurrence must stay locked while the first raise runs; clicking must not start a second raise.
    expect((screen.getByTestId("system-nudge-primary") as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    expect(updateLimitsSettings).toHaveBeenCalledTimes(1);

    // Release the first raise -> lock clears, new occurrence shows its own unraised state and works.
    releaseFirstUpdate({ ...limits, session_spend_ceiling_nano_usd: 10 * NANO_PER_USD });
    await waitFor(() => {
      const btn = screen.getByTestId("system-nudge-primary") as HTMLButtonElement;
      expect(btn.disabled).toBe(false);
      expect(btn.textContent).toBe("Raise ceiling & resume");
    });
    expect(updateLimitsSettings).toHaveBeenCalledTimes(1);
    expect(onResume).not.toHaveBeenCalled();

    fireEvent.click(screen.getByTestId("system-nudge-primary"));
    await waitFor(() => expect(updateLimitsSettings).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(onResume).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(spendCeilingReachedNotice(notices, "sess-inflight-repeat")).toBeUndefined());
  });
});
