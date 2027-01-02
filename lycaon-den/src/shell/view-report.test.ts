// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { createRoot, createSignal, flush } from "solid-js";
import type { ReplaceProjectViewRequest } from "../api/types.ts";
import { stubClient } from "../test/client-fixture.ts";
import { composeViews, offerViewFacet, setStageShown, startViewReporter, VIEW_RENEW_MS, type ViewFacet } from "./view-report.ts";

function offerFor(projectId: string, facet: () => ViewFacet | null) {
  return { projectId: () => projectId, facet };
}

describe("composeViews", () => {
  it("merges facets per project and keeps the first surface's answer", () => {
    const views = composeViews([
      offerFor("p", () => ({ editor: { document_id: "doc" } })),
      offerFor("p", () => ({ editor: { document_id: "other" }, folder: { root_id: "r", path: "src" } })),
      offerFor("q", () => ({ findings: [] })),
      offerFor("q", () => null),
    ]);
    expect(views.get("p")).toEqual({ editor: { document_id: "doc" }, folder: { root_id: "r", path: "src" } });
    expect(views.get("q")).toEqual({});
  });

  it("merges worker preview facets", () => {
    const preview = { workspace_key: "ws-1", incarnation: "inc-1", root_id: "r1", path: "src/config.ts" };
    const views = composeViews([
      offerFor("p", () => ({ preview })),
      offerFor("p", () => ({ folder: { root_id: "r1", path: "src", workspace_key: "ws-1", incarnation: "inc-1" } })),
    ]);
    expect(views.get("p")).toEqual({
      preview,
      folder: { root_id: "r1", path: "src", workspace_key: "ws-1", incarnation: "inc-1" },
    });
  });
});

describe("startViewReporter", () => {
  afterEach(() => vi.useRealTimers());

  function harness() {
    vi.useFakeTimers();
    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    const client = stubClient({
      replaceProjectView: vi.fn(async (projectId: string, req: ReplaceProjectViewRequest) => { calls.push([projectId, req]); }),
    });
    const stop = startViewReporter(() => client);
    return { calls, stop };
  }

  it("reports a shown surface, sends changes, renews it, and withdraws it once nothing is shown", async () => {
    const { calls, stop } = harness();
    setStageShown(true);
    const [facet, setFacet] = createSignal<ViewFacet | null>({ folder: { root_id: "r", path: "src" } });
    const dispose = createRoot((dispose) => { offerViewFacet(() => "p", facet); return dispose; });
    await vi.advanceTimersByTimeAsync(200);
    expect(calls.at(-1)?.[1].folder).toEqual({ root_id: "r", path: "src" });

    setFacet({ folder: { root_id: "r", path: "src/api" } });
    await vi.advanceTimersByTimeAsync(200);
    expect(calls.at(-1)?.[1].folder).toEqual({ root_id: "r", path: "src/api" });

    const sent = calls.length;
    await vi.advanceTimersByTimeAsync(VIEW_RENEW_MS);
    expect(calls.length).toBe(sent + 1);

    dispose();
    await vi.advanceTimersByTimeAsync(200);
    expect(calls.at(-1)?.[0]).toBe("p");
    expect(calls.at(-1)?.[1].folder).toBeNull();
    const withdrawn = calls.length;
    await vi.advanceTimersByTimeAsync(VIEW_RENEW_MS);
    expect(calls.length).toBe(withdrawn);
    stop();
  });

  it("reports nothing while the stage pane is hidden", async () => {
    const { calls, stop } = harness();
    setStageShown(false);
    const dispose = createRoot((dispose) => { offerViewFacet(() => "p", () => ({ folder: { root_id: "r", path: "src" } })); return dispose; });
    await vi.advanceTimersByTimeAsync(VIEW_RENEW_MS + 200);
    expect(calls).toHaveLength(0);
    dispose();
    stop();
  });

  it("retries a failed withdraw instead of forgetting the project view", async () => {
    vi.useFakeTimers();
    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    let failNextWithdraw = true;
    const client = stubClient({
      replaceProjectView: vi.fn(async (projectId: string, req: ReplaceProjectViewRequest) => {
        calls.push([projectId, req]);
        if (req.folder === null && failNextWithdraw) {
          failNextWithdraw = false;
          throw new Error("temporary failure");
        }
      }),
    });
    const stop = startViewReporter(() => client);
    setStageShown(true);
    const dispose = createRoot((dispose) => { offerViewFacet(() => "p", () => ({ folder: { root_id: "r", path: "src" } })); return dispose; });

    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(1);
    expect(calls[0]?.[1].folder).toEqual({ root_id: "r", path: "src" });

    dispose();
    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(2);
    expect(calls[1]?.[1].folder).toBeNull();

    // First withdraw failed; renewal must retry it.
    await vi.advanceTimersByTimeAsync(VIEW_RENEW_MS);
    expect(calls).toHaveLength(3);
    expect(calls[2]?.[0]).toBe("p");
    expect(calls[2]?.[1].folder).toBeNull();

    // Once the retry succeeds, subsequent renewals stay quiet.
    await vi.advanceTimersByTimeAsync(VIEW_RENEW_MS);
    expect(calls).toHaveLength(3);
    stop();
  });

  it("sends a newer report once the older one has failed, and tracks the newer one", async () => {
    vi.useFakeTimers();
    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    let rejectFirst!: (err: Error) => void;
    const client = stubClient({
      replaceProjectView: vi.fn((projectId: string, req: ReplaceProjectViewRequest) => {
        calls.push([projectId, req]);
        if (calls.length === 1) {
          return new Promise<void>((_resolve, reject) => { rejectFirst = reject; });
        }
        return Promise.resolve();
      }),
    });
    const stop = startViewReporter(() => client);
    setStageShown(true);
    const [facet, setFacet] = createSignal<ViewFacet | null>({ folder: { root_id: "r", path: "src/a" } });
    const dispose = createRoot((dispose) => { offerViewFacet(() => "p", facet); return dispose; });

    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(1);

    // Two reports on the way at once could arrive in reverse, so the newer one waits.
    flush(() => setFacet({ folder: { root_id: "r", path: "src/b" } }));
    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(1);

    rejectFirst(new Error("stale report failed"));
    await vi.advanceTimersByTimeAsync(0);
    expect(calls).toHaveLength(2);
    expect(calls[1]?.[1].folder).toEqual({ root_id: "r", path: "src/b" });

    // An unrelated project change must not resend the newer report as if it were forgotten.
    const disposeOther = createRoot((dispose) => { offerViewFacet(() => "other", () => ({ folder: { root_id: "r2", path: "docs" } })); return dispose; });
    flush();
    await vi.advanceTimersByTimeAsync(200);
    expect(calls.filter(([id]) => id === "p")).toHaveLength(2);

    // Withdrawing still fires because the newer report remains tracked.
    flush(() => dispose());
    await vi.advanceTimersByTimeAsync(200);
    const pCalls = calls.filter(([id]) => id === "p");
    expect(pCalls).toHaveLength(3);
    expect(pCalls[2]?.[1].folder).toBeNull();

    flush(() => disposeOther());
    stop();
  });

  it("shows a project again once its withdraw has failed, and tracks the new report", async () => {
    vi.useFakeTimers();
    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    let rejectWithdraw!: (err: Error) => void;
    const client = stubClient({
      replaceProjectView: vi.fn((projectId: string, req: ReplaceProjectViewRequest) => {
        calls.push([projectId, req]);
        if (calls.length === 2) {
          return new Promise<void>((_resolve, reject) => { rejectWithdraw = reject; });
        }
        return Promise.resolve();
      }),
    });
    const stop = startViewReporter(() => client);
    setStageShown(true);
    const [facet, setFacet] = createSignal<ViewFacet | null>({ folder: { root_id: "r", path: "src/a" } });
    const dispose = createRoot((dispose) => { offerViewFacet(() => "p", facet); return dispose; });

    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(1);

    // Withdraw begins and stays in flight.
    flush(() => setFacet(null));
    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(2);
    expect(calls[1]?.[1].folder).toBeNull();

    // A newer report waits for the withdraw, so the withdraw cannot arrive after it.
    flush(() => setFacet({ folder: { root_id: "r", path: "src/b" } }));
    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(2);

    rejectWithdraw(new Error("stale withdraw failed"));
    await vi.advanceTimersByTimeAsync(0);
    expect(calls).toHaveLength(3);
    expect(calls[2]?.[1].folder).toEqual({ root_id: "r", path: "src/b" });

    const disposeOther = createRoot((dispose) => { offerViewFacet(() => "other", () => ({ folder: { root_id: "r2", path: "docs" } })); return dispose; });
    flush();
    await vi.advanceTimersByTimeAsync(200);
    expect(calls.filter(([id]) => id === "p")).toHaveLength(3);

    // Later closing the surface still withdraws the newer report.
    flush(() => dispose());
    await vi.advanceTimersByTimeAsync(200);
    const pCalls = calls.filter(([id]) => id === "p");
    expect(pCalls).toHaveLength(4);
    expect(pCalls[3]?.[1].folder).toBeNull();

    flush(() => disposeOther());
    stop();
  });

  it("still withdraws when an earlier report succeeds after a replacement report fails", async () => {
    vi.useFakeTimers();
    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    let resolveFirst!: () => void;
    let rejectSecond!: (err: Error) => void;
    const client = stubClient({
      replaceProjectView: vi.fn((projectId: string, req: ReplaceProjectViewRequest) => {
        calls.push([projectId, req]);
        if (calls.length === 1) {
          return new Promise<void>((resolve) => { resolveFirst = resolve; });
        }
        if (calls.length === 2) {
          return new Promise<void>((_resolve, reject) => { rejectSecond = reject; });
        }
        return Promise.resolve();
      }),
    });
    const stop = startViewReporter(() => client);
    setStageShown(true);
    const [facet, setFacet] = createSignal<ViewFacet | null>({ folder: { root_id: "r", path: "src/a" } });
    const dispose = createRoot((dispose) => { offerViewFacet(() => "p", facet); return dispose; });

    // Report A is sent and stays in flight.
    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(1);

    // Report A succeeds on the host, then the waiting report B is sent and fails.
    flush(() => setFacet({ folder: { root_id: "r", path: "src/b" } }));
    await vi.advanceTimersByTimeAsync(200);
    resolveFirst();
    await vi.advanceTimersByTimeAsync(0);
    expect(calls).toHaveLength(2);
    rejectSecond(new Error("replacement failed"));
    await vi.advanceTimersByTimeAsync(0);

    // Closing the view must still send a withdrawal because the host holds A.
    flush(() => dispose());
    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(3);
    expect(calls[2]?.[0]).toBe("p");
    expect(calls[2]?.[1].folder).toBeNull();
    stop();
  });

  it("sends withdrawal immediately on pagehide even while an earlier report is still in flight", async () => {
    vi.useFakeTimers();
    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    let resolveFirst!: () => void;
    const client = stubClient({
      replaceProjectView: vi.fn((projectId: string, req: ReplaceProjectViewRequest) => {
        calls.push([projectId, req]);
        if (calls.length === 1) {
          return new Promise<void>((resolve) => { resolveFirst = resolve; });
        }
        return Promise.resolve();
      }),
    });
    const stop = startViewReporter(() => client);
    setStageShown(true);
    const dispose = createRoot((d) => {
      offerViewFacet(() => "p", () => ({ folder: { root_id: "r", path: "src/a" } }));
      return d;
    });

    await vi.advanceTimersByTimeAsync(200);
    expect(calls).toHaveLength(1);

    // Trigger pagehide while the first report is still in flight.
    window.dispatchEvent(new Event("pagehide"));
    expect(calls).toHaveLength(2);
    expect(calls[1]?.[0]).toBe("p");
    expect(calls[1]?.[1].folder).toBeNull();

    resolveFirst();
    await Promise.resolve();
    dispose();
    stop();
  });
});
