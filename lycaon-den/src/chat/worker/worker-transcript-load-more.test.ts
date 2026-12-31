// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import type { Message, WorkerTask } from "../../api/types.ts";
import { flushScrollportFrameForTests } from "../../platform/scrolling/scrollport-frame.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  applyTranscriptPage,
  emptyTranscriptWindow,
  installTailWindow,
  transcriptPageRequest,
  type TranscriptWindow,
} from "../transcript/layout/transcript-window.ts";
import {
  ensureWorkerTranscriptRevealAnchorLoaded,
  loadWorkerTranscriptPage,
  watchWorkerTranscriptLoadMore,
  workerTranscriptEdgeInReach,
} from "./worker-transcript-load-more.ts";

function rows(from: number, to: number): Message[] {
  return Array.from({ length: to - from + 1 }, (_, i) => ({
    id: `m${from + i}`, ord: from + i, seq: from + i, content: "", created_at: "t",
    role: "assistant", origin: "model", authority: "none", trust_tier: "trusted",
  }));
}

function page(messages: Message[], before: boolean, after: boolean) {
  return { messages, hasMoreBefore: before, hasMoreAfter: after };
}

const viewport = { top: 100, bottom: 900 };

describe("worker transcript edge in reach", () => {
  const withHistory = installTailWindow(emptyTranscriptWindow(), page(rows(901, 1000), true, false), { resetPages: true });
  const withGap: TranscriptWindow = applyTranscriptPage(
    withHistory,
    transcriptPageRequest(withHistory, "start")!,
    page(rows(1, 100), false, true),
  )!;

  it("reads from the first row when the reader meets the activity from above", () => {
    expect(workerTranscriptEdgeInReach(withHistory, { top: 400, bottom: 5000 }, viewport, { fromAbove: true })).toBe("start");
  });

  it("extends older history only for a reader inside the activity", () => {
    expect(workerTranscriptEdgeInReach(withHistory, { top: 400, bottom: 5000 }, viewport, { fromAbove: false })).toBeUndefined();
    expect(workerTranscriptEdgeInReach(withHistory, { top: -1000, bottom: 5000 }, viewport, { fromAbove: false })).toBe("older");
    // Beyond two viewports of lookahead the reader is not near the edge yet.
    expect(workerTranscriptEdgeInReach(withHistory, { top: -1600, bottom: 5000 }, viewport, { fromAbove: false })).toBeUndefined();
  });

  it("reads toward the tail when the end of contiguous history comes into reach", () => {
    expect(workerTranscriptEdgeInReach(withGap, { top: -4000, bottom: 2000 }, viewport, { fromAbove: false })).toBe("newer");
    expect(workerTranscriptEdgeInReach(withGap, { top: -4000, bottom: 3000 }, viewport, { fromAbove: false })).toBeUndefined();
    // A reader below the activity is not reading toward its end.
    expect(workerTranscriptEdgeInReach(withGap, { top: -4000, bottom: 50 }, viewport, { fromAbove: false })).toBeUndefined();
  });

  it("asks for nothing once the whole transcript is resident", () => {
    const whole = installTailWindow(emptyTranscriptWindow(), page(rows(1, 100), false, false), { resetPages: true });
    expect(workerTranscriptEdgeInReach(whole, { top: 400, bottom: 900 }, viewport, { fromAbove: true })).toBeUndefined();
  });

  it("pauses after a failed page load at an unchanged edge and retries after scroll motion", async () => {
    const frames: FrameRequestCallback[] = [];
    const raf = vi.spyOn(globalThis, "requestAnimationFrame").mockImplementation((cb) => {
      frames.push(cb);
      return frames.length;
    });
    const caf = vi.spyOn(globalThis, "cancelAnimationFrame").mockImplementation(() => {});
    const drainMicrotasks = async () => {
      for (let i = 0; i < 8; i++) await Promise.resolve();
    };
    const flushFrames = async (limit = 5) => {
      await drainMicrotasks();
      for (let i = 0; i < limit && frames.length > 0; i++) {
        const batch = frames.splice(0, frames.length);
        for (const cb of batch) cb(performance.now());
        await drainMicrotasks();
      }
    };

    const vp = document.createElement("div");
    vp.getBoundingClientRect = () => ({ top: 100, bottom: 900, left: 0, right: 400, width: 400, height: 800, x: 0, y: 100, toJSON: () => ({}) });
    const act = document.createElement("div");
    act.getBoundingClientRect = () => ({ top: -200, bottom: 5000, left: 0, right: 400, width: 400, height: 5200, x: 0, y: -200, toJSON: () => ({}) });

    let shouldFail = true;
    const whole = installTailWindow(emptyTranscriptWindow(), page(rows(1, 100), false, false), { resetPages: true });
    let currentResident = withHistory;
    const load = vi.fn(async () => {
      if (shouldFail) throw new Error("network error");
      currentResident = whole;
      return true;
    });
    const loadingStates: Array<string | undefined> = [];

    const watcher = watchWorkerTranscriptLoadMore({
      viewport: vp,
      activity: () => act,
      resident: () => currentResident,
      load,
      onLoading: (edge) => loadingStates.push(edge),
    });

    try {
      watcher.check();
      await Promise.resolve();
      await Promise.resolve();
      await flushFrames(5);

      // Must not hot-loop on subsequent frames while the edge is unchanged.
      expect(load).toHaveBeenCalledTimes(1);
      expect(loadingStates[loadingStates.length - 1]).toBeUndefined();

      // Explicit scroll motion clears the failure hold and allows a retry.
      shouldFail = false;
      vp.scrollTop = 25;
      vp.dispatchEvent(new Event("scroll"));
      await flushFrames(2);
      expect(load).toHaveBeenCalledTimes(2);

      // After stop, further scroll events do not trigger loads.
      watcher.stop();
      vp.scrollTop = 50;
      vp.dispatchEvent(new Event("scroll"));
      await flushFrames(2);
      expect(load).toHaveBeenCalledTimes(2);
    } finally {
      watcher.stop();
      raf.mockRestore();
      caf.mockRestore();
    }
  });
});

describe("ensureWorkerTranscriptRevealAnchorLoaded", () => {
  const worker = { child_session_id: "child-1" } as WorkerTask;
  const session = rows(1, 400);

  function pagedWorker() {
    const listSessionMessages = vi.fn(async (_id: string, opts?: { beforeMessageId?: string; from?: "oldest" }) => {
      const end = opts?.from ? 100 : session.findIndex((row) => row.id === opts?.beforeMessageId);
      const start = Math.max(0, end - 100);
      return {
        messages: session.slice(start, end),
        ...(start > 0 ? { before_cursor: "older" } : {}),
        ...(end < session.length ? { after_cursor: "newer" } : {}),
        watermark: 0,
      };
    });
    const appStore = createAppStore();
    appStore.actions.installWorkerTranscriptTail("child-1", {
      messages: session.slice(300), before_cursor: "older", watermark: 0, turn_clocks: {}, turn_loads: {},
    });
    return { appStore, client: stubClient({ listSessionMessages }) };
  }

  it("keeps reading back when scrolling applied the same page first", async () => {
    const { appStore, client } = pagedWorker();
    const scrolled = loadWorkerTranscriptPage(client, appStore, worker, "older");
    const found = ensureWorkerTranscriptRevealAnchorLoaded(client, appStore, worker, { chicklet: "message", anchorId: "m50" });
    expect(await scrolled).toBe(true);
    expect(await found).toBe(true);
    expect(appStore.state.workerTranscripts["child-1"]?.rows.some((row) => row.id === "m50")).toBe(true);
  });

  it("reaches rows between the first page and the tail", async () => {
    const { appStore, client } = pagedWorker();
    expect(await loadWorkerTranscriptPage(client, appStore, worker, "start")).toBe(true);
    expect(await ensureWorkerTranscriptRevealAnchorLoaded(client, appStore, worker, { chicklet: "message", anchorId: "m150" })).toBe(true);
    const window = appStore.state.workerTranscripts["child-1"]?.window;
    expect(window?.hasTailGap).toBe(false);
    expect(await ensureWorkerTranscriptRevealAnchorLoaded(client, appStore, worker, { chicklet: "message", anchorId: "gone" })).toBe(false);
  });
});

describe("watchWorkerTranscriptLoadMore", () => {
  const makePair = () => {
    const vp = document.createElement("div");
    const activity = document.createElement("div");
    vp.getBoundingClientRect = () =>
      ({ top: 0, bottom: 400, left: 0, right: 400, width: 400, height: 400, x: 0, y: 0, toJSON: () => ({}) }) as DOMRect;
    // activity.top = -10 keeps the "older" edge within lookahead on every check.
    activity.getBoundingClientRect = () =>
      ({ top: -10, bottom: 300, left: 0, right: 400, width: 400, height: 310, x: 0, y: -10, toJSON: () => ({}) }) as DOMRect;
    return { vp, activity };
  };

  const flushMicrotasks = async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  };

  it("bounds rejecting loads on an unchanged viewport edge and resumes on scroll or cursor change", async () => {
    const { vp, activity } = makePair();
    let resident = installTailWindow(emptyTranscriptWindow(), page(rows(50, 60), true, false), { resetPages: true });
    let shouldReject = true;
    const load = vi.fn(async () => {
      if (shouldReject) throw new Error("transient-network");
      return true;
    });
    const onLoading = vi.fn();

    const watcher = watchWorkerTranscriptLoadMore({
      viewport: vp,
      activity: () => activity,
      resident: () => resident,
      load,
      onLoading,
    });

    watcher.check();
    await flushMicrotasks();
    // Drive multiple controlled scrollport frames with no scroll or cursor change: must stay bounded at 1 call.
    for (let i = 0; i < 5; i += 1) {
      flushScrollportFrameForTests(vp);
      await flushMicrotasks();
    }
    expect(load).toHaveBeenCalledTimes(1);
    expect(onLoading).toHaveBeenLastCalledWith(undefined);

    // Resumed scroll activity clears the stall and retries once.
    shouldReject = false;
    vp.dispatchEvent(new Event("scroll"));
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(2);

    // Updating the resident cursor also allows a new bounded request.
    resident = installTailWindow(emptyTranscriptWindow(), page(rows(40, 50), true, false), { resetPages: true });
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(3);

    watcher.stop();
  });

  it("ignores settlement and schedules no further frames after disposal while in flight", async () => {
    const { vp, activity } = makePair();
    const resident = installTailWindow(emptyTranscriptWindow(), page(rows(50, 60), true, false), { resetPages: true });
    let rejectLoad!: (reason?: unknown) => void;
    const load = vi.fn(
      () =>
        new Promise<boolean>((_resolve, reject) => {
          rejectLoad = reject;
        }),
    );
    const onLoading = vi.fn();

    const watcher = watchWorkerTranscriptLoadMore({
      viewport: vp,
      activity: () => activity,
      resident: () => resident,
      load,
      onLoading,
    });

    watcher.check();
    expect(load).toHaveBeenCalledTimes(1);
    expect(onLoading).toHaveBeenCalledWith("older");

    watcher.stop();
    onLoading.mockClear();
    rejectLoad(new Error("aborted-after-stop"));
    await flushMicrotasks();
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();

    expect(onLoading).not.toHaveBeenCalled();
    expect(load).toHaveBeenCalledTimes(1);
  });

  it("holds after a false load at an unchanged cursor until scroll clears the stall", async () => {
    const { vp, activity } = makePair();
    const resident = installTailWindow(emptyTranscriptWindow(), page(rows(50, 60), true, false), { resetPages: true });
    const load = vi.fn(async () => false);
    const onLoading = vi.fn();

    const watcher = watchWorkerTranscriptLoadMore({
      viewport: vp,
      activity: () => activity,
      resident: () => resident,
      load,
      onLoading,
    });

    watcher.check();
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(1);

    // Without scroll motion, further checks at the same cursor do not call load again.
    watcher.check();
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(1);

    // Scroll motion clears the stall and allows one more load attempt.
    vp.dispatchEvent(new Event("scroll"));
    flushScrollportFrameForTests(vp);
    await flushMicrotasks();
    expect(load).toHaveBeenCalledTimes(2);

    watcher.stop();
  });
});
